package blobfile

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func hash(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func TestPut(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "blobs") // missing: Put makes it
	b := []byte("a screenshot")
	name := hash(b)
	for range 2 { // again: the same bytes, harmless
		n, err := Put(dir, name, bytes.NewReader(b), 100)
		if err != nil || n != int64(len(b)) {
			t.Fatalf("Put: %d %v", n, err)
		}
		got, err := os.ReadFile(filepath.Join(dir, name[:2], name))
		if err != nil || !bytes.Equal(got, b) {
			t.Fatalf("stored %q %v", got, err)
		}
	}
	if n, err := Put(dir, hash(nil), strings.NewReader(""), 100); err != nil || n != 0 {
		t.Fatalf("empty blob: %d %v", n, err)
	}
	if n, err := Put(dir, name, bytes.NewReader(b), int64(len(b))); err != nil || n != int64(len(b)) {
		t.Fatalf("exactly max: %d %v", n, err)
	}
	onlyBlobs(t, dir)
}

func TestPutRefuses(t *testing.T) {
	b := []byte("a screenshot")
	for what, c := range map[string]struct {
		name string
		body io.Reader
		max  int64
		want error
	}{
		"upper case":    {strings.ToUpper(hash(b)), bytes.NewReader(b), 100, ErrName},
		"short":         {hash(b)[:63], bytes.NewReader(b), 100, ErrName},
		"not hex":       {hash(b)[:62] + "zz", bytes.NewReader(b), 100, ErrName},
		"path":          {"../" + hash(b)[3:], bytes.NewReader(b), 100, ErrName},
		"other bytes":   {hash(b), strings.NewReader("another screenshot"), 100, ErrMismatch},
		"cut short":     {hash(b), bytes.NewReader(b[:5]), 100, ErrMismatch},
		"one too many":  {hash(b), bytes.NewReader(b), int64(len(b)) - 1, ErrTooBig},
		"broken reader": {hash(b), io.MultiReader(bytes.NewReader(b[:5]), errReader{}), 100, errBroken},
	} {
		t.Run(what, func(t *testing.T) {
			dir := t.TempDir()
			if _, err := Put(dir, c.name, c.body, c.max); !errors.Is(err, c.want) {
				t.Fatalf("Put: %v, want %v", err, c.want)
			}
			onlyBlobs(t, dir) // no blob, no temporary file
			if c.want != ErrName {
				if _, err := os.Stat(filepath.Join(dir, c.name[:2], c.name)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("a blob was kept: %v", err)
				}
			}
		})
	}
}

// The directories may be there already, made by another Put that has not
// synced their parents yet: Put syncs every parent on the way and the
// blob's directory after the rename.
func TestPutSyncsTheDirectories(t *testing.T) {
	b := []byte("a screenshot")
	name := hash(b)
	dir := filepath.Join(t.TempDir(), "blobs")
	sub := filepath.Join(dir, name[:2])
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	var synced []string
	real := syncDir
	syncDir = func(d string) error { synced = append(synced, d); return real(d) }
	defer func() { syncDir = real }()
	if _, err := Put(dir, name, bytes.NewReader(b), 100); err != nil {
		t.Fatal(err)
	}
	if want := []string{filepath.Dir(dir), dir, sub}; !slices.Equal(synced, want) {
		t.Fatalf("synced %q, want %q", synced, want)
	}
}

var errBroken = errors.New("broken")

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errBroken }

// onlyBlobs: every file under dir is a blob in its place, named by its hash.
func onlyBlobs(t *testing.T, dir string) {
	t.Helper()
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, _ := os.ReadFile(p)
		if rel, _ := filepath.Rel(dir, p); rel != filepath.Join(hash(b)[:2], hash(b)) {
			t.Errorf("%s is not a blob in its place", rel)
		}
		return nil
	})
}

func TestPrepare(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	var synced []string
	real := syncDir
	syncDir = func(d string) error { synced = append(synced, d); return real(d) }
	defer func() { syncDir = real }()
	// Made, its parent synced, and the same path given back.
	if got, err := Prepare(filepath.Join(root, "blobs")); err != nil || got != filepath.Join(root, "blobs") {
		t.Fatalf("%q, %v", got, err)
	}
	if len(synced) != 1 || synced[0] != root {
		t.Errorf("synced %q, want the parent", synced)
	}
	// Only the last directory is made: a missing parent is an error.
	if _, err := Prepare(filepath.Join(root, "var", "blobs")); err == nil {
		t.Error("made a directory under a missing parent")
	}
	if _, err := os.Stat(filepath.Join(root, "var")); !os.IsNotExist(err) {
		t.Errorf("var: %v", err)
	}
	// Links are resolved: a link, and a link followed by "..", give the
	// directory Put will write.
	os.Mkdir(filepath.Join(root, "a"), 0o700)
	os.Mkdir(filepath.Join(root, "a", "b"), 0o700)
	os.Symlink(filepath.Join(root, "a", "b"), filepath.Join(root, "link"))
	if got, err := Prepare(filepath.Join(root, "link")); err != nil || got != filepath.Join(root, "a", "b") {
		t.Errorf("link: %q, %v", got, err)
	}
	// Not filepath.Join, which would clean "link/.." away as text: the
	// system reads it as a/b/.., so c goes in a.
	if got, err := Prepare(root + "/link/../c"); err != nil || got != filepath.Join(root, "a", "c") {
		t.Errorf("link/..: %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(root, "c")); !os.IsNotExist(err) {
		t.Errorf("made c beside the link: %v", err)
	}
	// Relative, from a working directory entered through a link: ".." is
	// the parent of the link's target, also with a blobs beside the link.
	os.Mkdir(filepath.Join(root, "vol"), 0o700)
	os.Mkdir(filepath.Join(root, "vol", "deep"), 0o700)
	os.Symlink(filepath.Join(root, "vol", "deep"), filepath.Join(root, "in"))
	os.Mkdir(filepath.Join(root, "blobs2"), 0o700)
	t.Chdir(filepath.Join(root, "in")) // sets $PWD, through the link
	if got, err := Prepare("../blobs2"); err != nil || got != filepath.Join(root, "vol", "blobs2") {
		t.Errorf("relative: %q, %v", got, err)
	}
	// A directory that cannot be written is refused at once.
	if os.Geteuid() != 0 {
		ro := filepath.Join(root, "ro")
		os.Mkdir(ro, 0o500)
		if _, err := Prepare(ro); err == nil {
			t.Error("a read-only directory was taken")
		}
	}
	if m, _ := filepath.Glob(filepath.Join(root, "*", ".prepare-*")); len(m) > 0 {
		t.Errorf("left %q", m)
	}
}
