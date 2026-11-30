package main

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"

	"github.com/popododo0720/factory/internal/jsonin"
)

// readAnswer is the one way the CLI reads a server's answer into out (a
// pointer to a proto/api type). It is true only when:
//
//  1. raw passes jsonin.Check, the server's own strict reading of requests:
//     valid UTF-8, no escape of half a surrogate pair, no key twice, one
//     value. Then encoding/json decodes what the bytes say, not U+FFFD or
//     the last of two keys;
//  2. it decodes into out;
//  3. every field of out's type that has no omitempty is in raw by its
//     exact name and is not null, at every depth, no key differs from a
//     field's name only in case, and no list item is null (whole).
//
// A command compares the values it asked for after this (call's ok). What
// the CLI promises from that (Shared agent-update-cli rationale 4-7): exit
// 0 and the printed values come from an answer read this way that matches
// the request. It does not promise the peer did the work: a whole,
// matching answer made up by the peer is believed. TLS says who the peer
// is.
func readAnswer(raw []byte, out any) bool {
	return jsonin.Check(raw) == nil && json.Unmarshal(raw, out) == nil && whole(raw, reflect.TypeOf(out))
}

var unmarshaler = reflect.TypeFor[json.Unmarshaler]()

// whole is check 3 of readAnswer, as one walk over the tokens of raw, led
// by t: no value is copied out. raw has passed jsonin.Check (no key comes
// twice). A type that decodes itself (time.Time, json.RawMessage) is whole
// as decoded. A struct with an embedded field is refused: proto/api has
// none, and the walk would not know its fields.
func whole(raw []byte, t reflect.Type) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	ok, null := walk(dec, t)
	return ok && !null
}

// field is a struct field as JSON names it.
type field struct {
	name      string
	t         reflect.Type
	omitEmpty bool
}

// fields lists t's JSON fields; ok is false for an embedded one.
func fields(t reflect.Type) (fs []field, ok bool) {
	for i := range t.NumField() {
		f := t.Field(i)
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		switch {
		case f.Anonymous:
			return nil, false
		case !f.IsExported() || name == "-":
			continue
		case name == "":
			name = f.Name
		}
		fs = append(fs, field{name, f.Type, strings.Contains(","+opts+",", ",omitempty,")})
	}
	return fs, true
}

// walk reads one value of type t (nil: any, unchecked). null says the value
// was null; the caller decides whether that may be.
func walk(dec *json.Decoder, t reflect.Type) (ok, null bool) {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t != nil && reflect.PointerTo(t).Implements(unmarshaler) {
		t = nil
	}
	tok, err := dec.Token()
	switch {
	case err != nil:
		return false, false
	case tok == nil:
		return true, true
	}
	switch tok {
	case json.Delim('{'):
		var fs []field
		if t != nil && t.Kind() == reflect.Struct {
			if fs, ok = fields(t); !ok {
				return false, false
			}
		}
		seen := map[string]bool{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return false, false
			}
			k := kt.(string)
			var ft reflect.Type
			known := false
			for _, f := range fs {
				switch {
				case k == f.name:
					ft, known = f.t, true
				case strings.EqualFold(k, f.name):
					return false, false // the decoder would take it for the field
				}
			}
			vok, vnull := walk(dec, ft)
			if !vok {
				return false, false
			}
			seen[k] = known && !vnull
		}
		if _, err := dec.Token(); err != nil {
			return false, false
		}
		for _, f := range fs {
			if !seen[f.name] && !f.omitEmpty {
				return false, false
			}
		}
	case json.Delim('['):
		var et reflect.Type
		if t != nil && t.Kind() == reflect.Slice {
			et = t.Elem()
		}
		for dec.More() {
			vok, vnull := walk(dec, et)
			if !vok || (et != nil && vnull) {
				return false, false
			}
		}
		if _, err := dec.Token(); err != nil {
			return false, false
		}
	}
	return true, false
}
