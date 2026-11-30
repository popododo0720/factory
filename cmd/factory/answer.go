package main

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/popododo0720/factory/internal/jsonin"
)

// readAnswer is the one way the CLI reads a server's answer into out (a
// pointer to a proto/api type). It is true only when:
//
//  1. raw is valid UTF-8 and decodes into out;
//  2. what the CLI reads of it is what the bytes say: in every part out's
//     type decodes (not a json.RawMessage), no object has a key twice and
//     no string an escape of half a surrogate pair (jsonin.Surrogates).
//     encoding/json would read the last of two keys and U+FFFD;
//  3. every field of out's type that has no omitempty is there by its exact
//     name and is not null, at every depth, no key differs from a field's
//     name only in case, and no list item is null.
//
// A json.RawMessage (a record's payload: the adapter's line as it came,
// proto/adapter/SPEC.md) is passed on as the server stored it, keys twice
// and half pairs too: the CLI does not read inside it, and refusing it would
// leave a stored record unreadable (review #65 r1). The rules of 2 are the
// server's for requests (internal/jsonin), applied to what the CLI reads.
//
// A command compares the values it asked for after this (call's ok). What
// the CLI promises from that (Shared agent-update-cli rationale 4-7): exit
// 0 and the printed values come from an answer read this way that matches
// the request. It does not promise the peer did the work: a whole,
// matching answer made up by the peer is believed. TLS says who the peer
// is.
func readAnswer(raw []byte, out any) bool {
	if !utf8.Valid(raw) || json.Unmarshal(raw, out) != nil {
		return false
	}
	w := walker{dec: json.NewDecoder(bytes.NewReader(raw)), raw: raw}
	w.dec.UseNumber()
	ok, null := w.walk(reflect.TypeOf(out), true)
	return ok && !null
}

var (
	unmarshaler = reflect.TypeFor[json.Unmarshaler]()
	rawMessage  = reflect.TypeFor[json.RawMessage]()
)

// field is a struct field as JSON names it.
type field struct {
	name      string
	t         reflect.Type
	omitEmpty bool
}

// fields lists t's JSON fields; ok is false for an embedded one: proto/api
// has none, and the walk would not know its fields.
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

// walker is checks 2 and 3 of readAnswer, as one walk over the tokens of
// raw, led by the type: no value is copied out.
type walker struct {
	dec *json.Decoder
	raw []byte
}

// token reads the next token. strict: a string (key or value) has no
// escape of half a surrogate pair, as written in raw.
func (w *walker) token(strict bool) (json.Token, bool) {
	from := w.dec.InputOffset()
	tok, err := w.dec.Token()
	if err != nil {
		return nil, false
	}
	if _, s := tok.(string); s && strict && jsonin.Surrogates(w.raw[from:w.dec.InputOffset()]) != nil {
		return nil, false
	}
	return tok, true
}

// walk reads one value of type t (nil: a value out does not have, checked
// by rule 2 only). strict is false inside a json.RawMessage. null says the
// value was null; the caller decides whether that may be.
func (w *walker) walk(t reflect.Type, strict bool) (ok, null bool) {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == rawMessage {
		t, strict = nil, false
	}
	if t != nil && reflect.PointerTo(t).Implements(unmarshaler) {
		t = nil
	}
	tok, ok := w.token(strict)
	switch {
	case !ok:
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
		keys := map[string]bool{}
		there := map[string]bool{}
		for w.dec.More() {
			kt, ok := w.token(strict)
			if !ok {
				return false, false
			}
			k := kt.(string)
			if strict && keys[k] {
				return false, false
			}
			keys[k] = true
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
			vok, vnull := w.walk(ft, strict)
			if !vok {
				return false, false
			}
			there[k] = known && !vnull
		}
		if _, ok := w.token(strict); !ok {
			return false, false
		}
		for _, f := range fs {
			if !there[f.name] && !f.omitEmpty {
				return false, false
			}
		}
	case json.Delim('['):
		var et reflect.Type
		if t != nil && t.Kind() == reflect.Slice {
			et = t.Elem()
		}
		for w.dec.More() {
			vok, vnull := w.walk(et, strict)
			if !vok || (et != nil && vnull) {
				return false, false
			}
		}
		if _, ok := w.token(strict); !ok {
			return false, false
		}
	}
	return true, false
}
