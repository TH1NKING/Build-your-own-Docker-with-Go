//go:build linux

package sandboxsupervisor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"unicode/utf8"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/jsonobject"
)

func decodeStrictJSON(payload []byte, target any, allowedFields ...string) error {
	if !utf8.Valid(payload) {
		return errors.New("JSON is not valid UTF-8")
	}
	// Check exact names while checking duplicates. Materializing every field
	// in a RawMessage map here would copy the whole bounded result again.
	fields := json.NewDecoder(bytes.NewReader(payload))
	err := jsonobject.Decode(fields, func(name string) error {
		if !slices.Contains(allowedFields, name) {
			return fmt.Errorf("JSON object contains unknown field %q", name)
		}
		return consumeJSONValue(fields)
	})
	if err != nil {
		return err
	}
	if _, err := fields.Token(); err != io.EOF {
		return errors.New("JSON contains trailing data")
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target)
}

func consumeJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return nil
	}

	switch delimiter {
	case '{':
		fields := make(map[string]struct{})
		for decoder.More() {
			nameToken, err := decoder.Token()
			if err != nil {
				return err
			}
			name, ok := nameToken.(string)
			if !ok {
				return errors.New("JSON object field name is not a string")
			}
			if _, duplicate := fields[name]; duplicate {
				return fmt.Errorf("JSON object contains duplicate field %q", name)
			}
			fields[name] = struct{}{}
			if err := consumeJSONValue(decoder); err != nil {
				return err
			}
		}
		end, err := decoder.Token()
		if err != nil {
			return err
		}
		if end != json.Delim('}') {
			return errors.New("JSON object is not terminated")
		}
		return nil
	case '[':
		for decoder.More() {
			if err := consumeJSONValue(decoder); err != nil {
				return err
			}
		}
		end, err := decoder.Token()
		if err != nil {
			return err
		}
		if end != json.Delim(']') {
			return errors.New("JSON array is not terminated")
		}
		return nil
	default:
		return fmt.Errorf("unexpected JSON delimiter %q", delimiter)
	}
}
