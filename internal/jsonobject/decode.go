// Package jsonobject reads closed JSON objects at protocol boundaries.
package jsonobject

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"unicode/utf8"
)

var errInvalid = errors.New("invalid or duplicate JSON object field")

// Decode consumes an object. The callback must read exactly one value for
// each key. Unlike struct decoding, names are exact and duplicates fail.
func Decode(d *json.Decoder, field func(string) error) error {
	token, err := d.Token()
	if err != nil || token != json.Delim('{') {
		return errInvalid
	}
	return fields(d, field)
}

func fields(d *json.Decoder, field func(string) error) error {
	seen := map[string]bool{}
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		// encoding/json also matches struct fields ignoring case. Reject
		// aliases before a later occurrence can overwrite an earlier value.
		folded := strings.ToUpper(key)
		if !ok || seen[folded] {
			return errInvalid
		}
		seen[folded] = true
		if err := field(key); err != nil {
			return err
		}
	}
	token, err := d.Token()
	if err != nil || token != json.Delim('}') {
		return errInvalid
	}
	return nil
}

// Validate checks one complete object including objects nested in arrays.
// An optional allowlist restricts the exact names of its top-level fields.
func Validate(raw []byte, allowed ...string) error {
	if !utf8.Valid(raw) {
		return errInvalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	err := Decode(d, func(name string) error {
		if allowed != nil && !slices.Contains(allowed, name) {
			return errInvalid
		}
		return consume(d)
	})
	if err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errInvalid
	}
	return nil
}

func consume(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		return fields(d, func(string) error { return consume(d) })
	case json.Delim('['):
		for d.More() {
			if err := consume(d); err != nil {
				return err
			}
		}
		if end, err := d.Token(); err != nil || end != json.Delim(']') {
			return errInvalid
		}
	}
	return nil
}
