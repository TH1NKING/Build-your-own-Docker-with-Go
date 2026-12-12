// Package jsonobject reads closed JSON objects at the model and Worker boundaries.
package jsonobject

import (
	"encoding/json"
	"errors"
)

var errInvalid = errors.New("invalid or duplicate JSON object field")

// Decode consumes an object. The callback must read exactly one value for
// each key. Unlike struct decoding, names are exact and duplicates fail.
func Decode(d *json.Decoder, field func(string) error) error {
	token, err := d.Token()
	if err != nil || token != json.Delim('{') {
		return errInvalid
	}
	seen := map[string]bool{}
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok || seen[key] {
			return errInvalid
		}
		seen[key] = true
		if err := field(key); err != nil {
			return err
		}
	}
	token, err = d.Token()
	if err != nil || token != json.Delim('}') {
		return errInvalid
	}
	return nil
}
