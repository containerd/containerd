//go:build linux

/*
   Copyright The containerd Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package restoreintent

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

// Version 1 field grammar matches Kata RestoreManifest. This checks exact JSON
// spelling, presence and primitive types ONLY. Kata remains responsible for deep
// declaration validation (BOM, roles, aliases, two disks); neither proves devices.
// No target session fields are added to the immutable source wire.
var manifestV1 = map[string]any{
	"schema_version":   "number",
	"logical_template": "string",
	"profile_id":       "string",
	"architecture":     "string",
	"cpu_template":     "string",
	"status":           "string",
	"evidence":         "string",
	"bom":              map[string]any{"firecracker": "string", "jailer": "string", "kernel": "string", "rootfs": "string", "shim": "string", "agent": "string"},
	"resources":        map[string]any{"vcpus": "number", "memory_mib": "number"},
	"memory":           map[string]any{"name": "string", "digest": "string", "size": "number"},
	"state":            map[string]any{"name": "string", "digest": "string", "size": "number"},
	"source":           map[string]any{"sandbox_id": "string", "infra": map[string]any{"guest_id": "string", "init_exec_token": "string"}, "workload": map[string]any{"guest_id": "string", "init_exec_token": "string"}},
	"disks":            []any{map[string]any{"role": "string", "slot": "string", "snapshot_key": "string", "lease_id": "string", "owner_id": "string", "device": map[string]any{"major": "number", "minor": "number", "dm_uuid": "string"}}},
}

func validateWire(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := readShape(d, manifestV1); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing manifest data")
	}
	var version struct {
		Version int `json:"schema_version"`
	}
	if json.Unmarshal(raw, &version) != nil || version.Version != 1 {
		return errors.New("unsupported manifest version")
	}
	return nil
}

func readShape(d *json.Decoder, shape any) error {
	token, err := d.Token()
	if err != nil {
		return errors.New("invalid manifest JSON")
	}
	switch s := shape.(type) {
	case string:
		switch strings.TrimPrefix(s, "opt:") {
		case "string":
			if _, ok := token.(string); ok {
				return nil
			}
		case "number":
			if _, ok := token.(json.Number); ok {
				return nil
			}
		case "any":
			// Tolerated extension key: the value is skipped without
			// validation. Presence stays optional (opt: prefix).
			return skipValue(d, token)
		}
	case map[string]any:
		if token != json.Delim('{') {
			break
		}
		seen := map[string]bool{}
		for d.More() {
			k, err := d.Token()
			if err != nil {
				return errors.New("invalid manifest key")
			}
			key, ok := k.(string)
			child, exists := s[key]
			if !ok || !exists || seen[key] {
				return errors.New("ambiguous manifest key")
			}
			seen[key] = true
			if err := readShape(d, child); err != nil {
				return err
			}
		}
		for key, child := range s {
			if seen[key] {
				continue
			}
			if opt, ok := child.(string); ok && strings.HasPrefix(opt, "opt:") {
				continue
			}
			return errors.New("missing manifest field")
		}
		end, err := d.Token()
		if err == nil && end == json.Delim('}') {
			return nil
		}
	case []any:
		if token != json.Delim('[') {
			break
		}
		for d.More() {
			if err := readShape(d, s[0]); err != nil {
				return err
			}
		}
		end, err := d.Token()
		if err == nil && end == json.Delim(']') {
			return nil
		}
	default:
		return errors.New("invalid manifest field type")
	}
	return errors.New("invalid manifest field type")
}

// skipValue advances the decoder past one already-consumed token's remainder
// (object body, array body, or a bare primitive).
func skipValue(d *json.Decoder, token json.Token) error {
	switch token {
	case json.Delim('{'), json.Delim('['):
	default:
		return nil
	}
	depth := 1
	for depth > 0 {
		t, err := d.Token()
		if err != nil {
			return errors.New("invalid manifest JSON")
		}
		switch t {
		case json.Delim('{'), json.Delim('['):
			depth++
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
	}
	return nil
}
