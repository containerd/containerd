package netns

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestWindowsNamespaceSettingsReadyOnCreate(t *testing.T) {
	unsupported := errors.New("unsupported HNS version")
	for _, testCase := range []struct {
		name    string
		request bool
		check   error
		wantErr error
	}{
		{name: "legacy without capability lookup", check: unsupported},
		{name: "supported", request: true},
		{name: "unsupported", request: true, check: unsupported, wantErr: unsupported},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			checked := false
			settings, err := windowsNamespaceSettings(testCase.request, func() error {
				checked = true
				return testCase.check
			})
			if checked != testCase.request || !errors.Is(err, testCase.wantErr) {
				t.Fatalf("capability checked = %t, error = %v", checked, err)
			}
			if err != nil {
				return
			}
			data, err := json.Marshal(settings)
			if err != nil {
				t.Fatal(err)
			}
			var properties map[string]json.RawMessage
			if err := json.Unmarshal(data, &properties); err != nil {
				t.Fatal(err)
			}
			value, present := properties["ReadyOnCreate"]
			if present != testCase.request || (present && string(value) != "true") {
				t.Fatalf("unexpected namespace request: %s", data)
			}
		})
	}
}
