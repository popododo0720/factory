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
// Only the objects on the way to a reference are written again, in their
// key order; every other value stays byte for byte as the adapter wrote it.
// An error wrapping errBlob is the adapter's: the line breaks blob.file.
func rewriteBlobs(raw []byte, typ string, keep func(name, mediaType string) (domain.BlobRef, error)) ([]byte, error) {
	if typ != adapter.EvToolStart && typ != adapter.EvToolEnd {
		return raw, nil
	}
	w := rewriter{keep: keep}
	return w.object(raw, func(key string) bool { return key == "args" || key == "result" })
}

type rewriter struct {
	keep func(name, mediaType string) (domain.BlobRef, error)
}

// value rewrites the references in one JSON value.
func (w rewriter) value(raw []byte) ([]byte, error) {
	switch t := bytes.TrimLeft(raw, " \t\r\n"); {
	case len(t) > 0 && t[0] == '{':
		return w.object(raw, func(string) bool { return true })
	case len(t) > 0 && t[0] == '[':
		var elems []json.RawMessage
		if err := json.Unmarshal(raw, &elems); err != nil {
			return nil, err
		}
		changed := false
		for i, e := range elems {
			out, err := w.value(e)
			if err != nil {
				return nil, err
			}
			if !bytes.Equal(out, e) {
				elems[i], changed = out, true
			}
		}
		if !changed {
			return raw, nil
		}
		var b bytes.Buffer
		b.WriteByte('[')
		for i, e := range elems {
			if i > 0 {
				b.WriteByte(',')
			}
			b.Write(e)
		}
		b.WriteByte(']')
		return b.Bytes(), nil
	}
	return raw, nil
}

// object rewrites the references in the values of the keys deep says, or
// keeps a reference in place of raw when raw is one.
func (w rewriter) object(raw []byte, deep func(key string) bool) ([]byte, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if _, err := d.Token(); err != nil { // {
		return nil, err
	}
	type field struct {
		key string
		val json.RawMessage
	}
	var fields []field
	for d.More() {
		k, err := d.Token()
		if err != nil {
			return nil, err
		}
		var v json.RawMessage
		if err := d.Decode(&v); err != nil {
			return nil, err
		}
		fields = append(fields, field{k.(string), v})
	}
	if len(fields) == 2 && fields[0].key != fields[1].key && isRefKey(fields[0].key) && isRefKey(fields[1].key) {
		return w.reference(fields[0].key, fields[0].val, fields[1].val)
	}
	changed := false
	for i, f := range fields {
		if !deep(f.key) {
			continue
		}
		out, err := w.value(f.val)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(out, f.val) {
			fields[i].val, changed = out, true
		}
	}
	if !changed {
		return raw, nil
	}
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := marshal(f.key)
		b.Write(k)
		b.WriteByte(':')
		b.Write(f.val)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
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

// keepBlob copies the adapter's file name in dir into the spool. The file
// must be a regular one, not a symlink, of at most adapter.MaxBlobBytes.
// O_NONBLOCK: opening a FIFO put in its place does not wait for a writer.
func keepBlob(sp *spool, dir, name, mediaType string) (domain.BlobRef, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return domain.BlobRef{}, fmt.Errorf("%w: blob %s: %v", errBlob, name, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	switch {
	case err != nil:
		return domain.BlobRef{}, fmt.Errorf("%w: blob %s: %v", errBlob, name, err)
	case !fi.Mode().IsRegular():
		return domain.BlobRef{}, fmt.Errorf("%w: blob %s is not a regular file", errBlob, name)
	case fi.Size() > adapter.MaxBlobBytes:
		return domain.BlobRef{}, fmt.Errorf("%w: blob %s is %d bytes, more than %d", errBlob, name, fi.Size(), adapter.MaxBlobBytes)
	}
	r := &readOf{r: f}
	sum, n, err := sp.KeepBlob(r, adapter.MaxBlobBytes)
	switch {
	case errors.Is(err, errBlobTooBig):
		return domain.BlobRef{}, fmt.Errorf("%w: blob %s grew past %d bytes while it was read", errBlob, name, adapter.MaxBlobBytes)
	case r.err != nil:
		return domain.BlobRef{}, fmt.Errorf("%w: blob %s: %v", errBlob, name, r.err)
	case err != nil:
		return domain.BlobRef{}, err // the spool's: fatal
	}
	return domain.BlobRef{Blob: sum, MediaType: mediaType, Bytes: n}, nil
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
