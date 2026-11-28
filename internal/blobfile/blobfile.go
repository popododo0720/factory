// Package blobfile keeps the server's blobs: files named by the sha256 of
// their bytes, at <dir>/<first two hex digits>/<sha256>. The gateway puts
// them (an agent's runner uploads); the api will open them.
//
// A file is only ever complete: the bytes go to a temporary file in the same
// directory while they are hashed, and only a file whose hash is its name is
// renamed into place, after an fsync of the file and then of the directory.
// A temporary file left by a crash is rubbish; nothing reads it.
package blobfile

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

var (
	ErrName     = errors.New("blobfile: a blob is named by 64 lowercase hex digits")
	ErrTooBig   = errors.New("blobfile: the blob is too big")
	ErrMismatch = errors.New("blobfile: the bytes do not hash to the name")
)

// ValidName says whether name is a sha256 in lowercase hex.
func ValidName(name string) bool {
	if len(name) != 2*sha256.Size {
		return false
	}
	for _, c := range []byte(name) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Put reads r to its end, at most max bytes, and keeps the bytes as blob
// name in dir if they hash to name. It returns how many bytes it stored. A
// blob already there is replaced by the same bytes, so a repeat is harmless.
func Put(dir, name string, r io.Reader, max int64) (int64, error) {
	if !ValidName(name) {
		return 0, ErrName
	}
	sub := filepath.Join(dir, name[:2])
	if err := mkdirSynced(dir); err != nil {
		return 0, err
	}
	if err := mkdirSynced(sub); err != nil {
		return 0, err
	}
	f, err := os.CreateTemp(sub, ".put-*")
	if err != nil {
		return 0, err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // a no-op once renamed
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, max+1))
	if err == nil && n > max {
		err = fmt.Errorf("%w: more than %d bytes", ErrTooBig, max)
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != name {
		err = ErrMismatch
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return 0, err
	}
	if err := os.Rename(tmp, filepath.Join(sub, name)); err != nil {
		return 0, err
	}
	return n, syncDir(sub)
}

// Prepare readies dir for Put and returns the path to give Put: absolute and
// with its links resolved, so the directory checked here is the one written
// later. The path is read the way the system reads it (a ".." after a link
// leaves the link's target), never cleaned as text first, and a relative one
// from the real working directory. dir's parent must
// exist (only dir itself is made, and its parent synced, so that nothing
// above it can vanish in a crash), and dir must be writable: Prepare makes
// and removes a file in it.
func Prepare(dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		// Relative to the real working directory: os.Getwd may answer with a
		// $PWD that goes through a link, where ".." means something else.
		wd, err := os.Getwd()
		if err == nil {
			wd, err = filepath.EvalSymlinks(wd)
		}
		if err != nil {
			return "", err
		}
		dir = wd + string(filepath.Separator) + dir // not Join, which would clean it
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	if err := syncDir(filepath.Dir(real)); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(real, ".prepare-*")
	if err != nil {
		return "", fmt.Errorf("blobfile: %s is not writable: %w", real, err)
	}
	f.Close()
	return real, os.Remove(f.Name())
}

// mkdirSynced makes dir if it is missing, and then syncs its parent so the
// entry survives a crash. Also when dir is there already: another Put may
// have made it and not synced its parent yet.
func mkdirSynced(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return syncDir(filepath.Dir(dir))
}

// syncDir is a variable so tests can see which directories are synced.
var syncDir = func(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}
