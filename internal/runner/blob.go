//go:build unix

package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/proto/adapter"
)

// errBlob is a blob reference that breaks SPEC.md rule blob.file.
var errBlob = errors.New("blob reference")

// rewriteBlobs replaces every blob reference in the args and result of a
// tool_start or tool_end line (SPEC.md section 5: an object of exactly
// blob_file and media_type, at any depth) with a server reference,
// {"blob":"<sha256>","media_type":"...","bytes":N} (domain.BlobRef), after
// keep has copied the file into the spool. Every other line comes back as
// it is.
//
// The references are spliced into raw: every other byte, keys and spaces
// included, stays as the adapter wrote it. An error wrapping errBlob is the
// adapter's: the line breaks blob.file.
func rewriteBlobs(raw []byte, typ string, keep func(name, mediaType string) (domain.BlobRef, error)) ([]byte, error) {
	if typ != adapter.EvToolStart && typ != adapter.EvToolEnd {
		return raw, nil
	}
	w := rewriter{keep: keep}
	return w.value(raw, func(key string) bool { return key == "args" || key == "result" })
}

type rewriter struct {
	keep func(name, mediaType string) (domain.BlobRef, error)
}

func all(string) bool { return true }

// value rewrites the references in one JSON value: in the members of an
// array, in the values of an object's keys that deep says, or the object
// itself when it is a reference.
func (w rewriter) value(raw []byte, deep func(key string) bool) ([]byte, error) {
	if t := bytes.TrimLeft(raw, " \t\r\n"); len(t) == 0 || t[0] != '{' && t[0] != '[' {
		return raw, nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	open, err := d.Token()
	if err != nil {
		return nil, err
	}
	object := open == json.Delim('{')
	type member struct {
		key string          // decoded, for objects
		val json.RawMessage // as written
		end int             // offset in raw just past val
	}
	var ms []member
	for d.More() {
		var m member
		if object {
			k, err := d.Token()
			if err != nil {
				return nil, err
			}
			m.key = k.(string)
		}
		if err := d.Decode(&m.val); err != nil {
			return nil, err
		}
		m.end = int(d.InputOffset())
		ms = append(ms, m)
	}
	if object && len(ms) == 2 && ms[0].key != ms[1].key && isRefKey(ms[0].key) && isRefKey(ms[1].key) {
		return w.reference(ms[0].key, ms[0].val, ms[1].val)
	}
	var out []byte
	done := 0 // raw[:done] is in out
	for _, m := range ms {
		if object && !deep(m.key) {
			continue
		}
		v, err := w.value(m.val, all)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(v, m.val) {
			out = append(append(out, raw[done:m.end-len(m.val)]...), v...)
			done = m.end
		}
	}
	if out == nil {
		return raw, nil
	}
	return append(out, raw[done:]...), nil
}

func isRefKey(k string) bool { return k == "blob_file" || k == "media_type" }

// reference keeps the file of {"blob_file", "media_type"} (in either order)
// and returns the server reference that stands in for it.
func (w rewriter) reference(firstKey string, first, second json.RawMessage) ([]byte, error) {
	file, typ := first, second
	if firstKey != "blob_file" {
		file, typ = second, first
	}
	var name, mediaType string // a blob_file that is not a string stays ""
	json.Unmarshal(file, &name)
	if json.Unmarshal(typ, &mediaType) != nil || mediaType == "" {
		return nil, fmt.Errorf("%w: blob %q has no media_type string", errBlob, name)
	}
	if name == "" || !filepath.IsLocal(name) || filepath.Base(name) != name {
		return nil, fmt.Errorf("%w: blob_file %q is not a plain file name in %s", errBlob, name, adapter.EnvBlobDir)
	}
	ref, err := w.keep(name, mediaType)
	if err != nil {
		return nil, err
	}
	return marshal(ref)
}

// keepBlob copies the adapter's file name in dir into the spool's tmp/. The
// file must be a regular one, not a symlink, of at most adapter.MaxBlobBytes.
// O_NONBLOCK: opening a FIFO put in its place does not wait for a writer.
func keepBlob(sp *spool, dir, name string) (keptBlob, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return keptBlob{}, fmt.Errorf("%w: blob %s: %v", errBlob, name, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	switch {
	case err != nil:
		return keptBlob{}, fmt.Errorf("%w: blob %s: %v", errBlob, name, err)
	case !fi.Mode().IsRegular():
		return keptBlob{}, fmt.Errorf("%w: blob %s is not a regular file", errBlob, name)
	case fi.Size() > adapter.MaxBlobBytes:
		return keptBlob{}, fmt.Errorf("%w: blob %s is %d bytes, more than %d", errBlob, name, fi.Size(), adapter.MaxBlobBytes)
	}
	r := &readOf{r: f}
	k, err := sp.KeepBlob(r, adapter.MaxBlobBytes)
	switch {
	case errors.Is(err, errBlobTooBig):
		return keptBlob{}, fmt.Errorf("%w: blob %s grew past %d bytes while it was read", errBlob, name, adapter.MaxBlobBytes)
	case r.err != nil:
		return keptBlob{}, fmt.Errorf("%w: blob %s: %v", errBlob, name, r.err)
	case err != nil:
		return keptBlob{}, err // the spool's: fatal
	}
	return k, nil
}

// blobsOf lists the blobs a record's event names: the blob of every server
// reference in it, an object of exactly blob (a sha256), media_type and
// bytes. Only the runner writes those (rewriteBlobs); one the adapter wrote
// itself names a blob the spool does not have, or has for another record.
func blobsOf(event []byte) []string {
	d := json.NewDecoder(bytes.NewReader(event))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return nil
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			name, _ := t["blob"].(string)
			_, mt := t["media_type"]
			_, n := t["bytes"]
			if len(t) == 3 && mt && n && isSHA256(name) {
				if !slices.Contains(out, name) {
					out = append(out, name)
				}
				return
			}
			for _, c := range t {
				walk(c)
			}
		case []any:
			for _, c := range t {
				walk(c)
			}
		}
	}
	walk(v)
	return out
}

// readOf keeps the error of reading the adapter's file apart from the
// spool's errors.
type readOf struct {
	r   io.Reader
	err error
}

func (r *readOf) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

// marshal is json.Marshal without HTML escapes and the newline.
func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}
