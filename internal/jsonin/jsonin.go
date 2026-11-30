// Package jsonin reads JSON that comes from outside (a request body, a
// config file) strictly, before encoding/json sees it. encoding/json quietly
// turns invalid UTF-8 and a lone surrogate escape into U+FFFD, keeps the last
// of two equal keys, and matches struct fields without regard to case; each
// of those once let a value through that the checks after it never saw.
//
// So: Object refuses all three, at every depth, and hands back the top-level
// fields by their exact spelling. Read nested objects with Object again.
// Standard library only.
package jsonin

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"
)

// Object reads data that must be one JSON object and nothing after it. It is
// refused when it is not valid UTF-8, when a string holds an escape of half
// a surrogate pair, or when any object in it has a key twice. The errors
// never repeat the data.
func Object(data []byte) (map[string]json.RawMessage, error) {
	if !utf8.Valid(data) {
		return nil, errors.New("not valid UTF-8")
	}
	if err := Surrogates(data); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("not an object")
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, errors.New("malformed")
		}
		k := tok.(string) // inside an object the decoder yields only string keys
		if _, dup := fields[k]; dup {
			return nil, errors.New("a key twice")
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, errors.New("malformed")
		}
		if err := noDuplicateKeys(v); err != nil {
			return nil, err
		}
		fields[k] = v
	}
	if _, err := dec.Token(); err != nil {
		return nil, errors.New("malformed")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("data after the object")
	}
	return fields, nil
}

// noDuplicateKeys walks a JSON value that is known to be well formed.
func noDuplicateKeys(v json.RawMessage) error {
	dec := json.NewDecoder(bytes.NewReader(v))
	dec.UseNumber() // a number is not read as float64: 1e1000 is JSON, and fine here
	var walk func() error
	walk = func() error {
		tok, err := dec.Token()
		if err != nil {
			return errors.New("malformed")
		}
		switch tok {
		case json.Delim('{'):
			seen := map[string]bool{}
			for dec.More() {
				k, err := dec.Token()
				if err != nil {
					return errors.New("malformed")
				}
				if seen[k.(string)] {
					return errors.New("a key twice")
				}
				seen[k.(string)] = true
				if err := walk(); err != nil {
					return err
				}
			}
			_, err = dec.Token()
		case json.Delim('['):
			for dec.More() {
				if err := walk(); err != nil {
					return err
				}
			}
			_, err = dec.Token()
		}
		if err != nil {
			return errors.New("malformed")
		}
		return nil
	}
	return walk()
}

// Surrogates refuses a \uD800-\uDFFF escape that is not a high one followed
// at once by a low one: encoding/json would decode it as U+FFFD. Strings are
// found by their quotes; data that is not JSON is the decoder's to refuse.
// Exported for a reader that checks only some strings of a value (the CLI:
// not the adapter's own lines a record carries as they came).
func Surrogates(data []byte) error {
	bad := errors.New("a string holds half of a surrogate pair")
	in := false
	for i := 0; i < len(data); i++ {
		switch c := data[i]; {
		case !in:
			in = c == '"'
		case c == '"':
			in = false
		case c == '\\' && i+1 < len(data):
			i++
			if data[i] != 'u' {
				continue
			}
			r, ok := hex4(data, i+1)
			switch {
			case !ok:
				continue
			case r >= 0xDC00 && r <= 0xDFFF:
				return bad
			case r >= 0xD800 && r <= 0xDBFF:
				if lo, ok := hex4(data, i+7); !ok || data[i+5] != '\\' || data[i+6] != 'u' || lo < 0xDC00 || lo > 0xDFFF {
					return bad
				}
				i += 10
			default:
				i += 4
			}
		}
	}
	return nil
}

func hex4(data []byte, at int) (rune, bool) {
	if at < 0 || at+4 > len(data) {
		return 0, false
	}
	var r rune
	for _, c := range data[at : at+4] {
		switch {
		case c >= '0' && c <= '9':
			r = r<<4 | rune(c-'0')
		case c >= 'a' && c <= 'f':
			r = r<<4 | rune(c-'a'+10)
		case c >= 'A' && c <= 'F':
			r = r<<4 | rune(c-'A'+10)
		default:
			return 0, false
		}
	}
	return r, true
}
