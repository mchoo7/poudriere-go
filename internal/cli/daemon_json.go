package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

// A map would discard repeated command, operation and user keys. Keep
// each JSON member in order and decode its value according to its role.
type daemonField struct {
	key string
	raw json.RawMessage
}

func daemonFields(data []byte) ([]daemonField, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if first, err := dec.Token(); err != nil || first != json.Delim('{') {
		return nil, errors.New("expected JSON object")
	}
	var fields []daemonField
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := k.(string)
		if !ok || key == "" || strings.ContainsRune(key, 0) {
			return nil, errors.New("invalid field name")
		}
		var value json.RawMessage
		if err = dec.Decode(&value); err != nil {
			return nil, err
		}
		fields = append(fields, daemonField{key, value})
	}
	_, err := dec.Token()
	return fields, err
}

// Numeric account IDs and boolean configuration settings are valid.
func settingText(raw json.RawMessage) string {
	if len(raw) == 0 || raw[0] == '{' || raw[0] == '[' || raw[0] == 'n' {
		return ""
	}
	if raw[0] != '"' {
		return string(raw)
	}
	var s string
	if json.Unmarshal(raw, &s) != nil || strings.ContainsRune(s, 0) {
		return ""
	}
	return s
}
