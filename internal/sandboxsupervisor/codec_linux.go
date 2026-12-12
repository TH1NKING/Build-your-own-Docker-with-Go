//go:build linux

package sandboxsupervisor

import (
	"bytes"
	"encoding/json"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/jsonobject"
)

func decodeStrictJSON(payload []byte, target any, allowedFields ...string) error {
	if err := jsonobject.Validate(payload, allowedFields...); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target)
}
