package tasks

import (
	"testing"

	"github.com/containerd/containerd/v2/core/runtime"
	"github.com/containerd/errdefs"
)

func TestParseRestoreAnnotations(t *testing.T) {
	phase, deferStart, err := parseRestoreAnnotations(map[string]string{
		"RestoreFromPath":                   "/trusted/restore",
		"io.containerd.restore.phase":       "sandbox",
		"io.containerd.restore.defer-start": "true",
	})
	if err != nil {
		t.Fatal(err)
	}
	if phase != runtime.RestorePhaseSandbox || !deferStart {
		t.Fatalf("got phase=%q deferStart=%v", phase, deferStart)
	}
}

func TestParseRestoreAnnotationsRejectsInvalidValues(t *testing.T) {
	for _, annotations := range []map[string]string{
		{"RestoreFromPath": "/trusted/restore", "io.containerd.restore.phase": "invalid", "io.containerd.restore.defer-start": "true"},
		{"RestoreFromPath": "/trusted/restore", "io.containerd.restore.phase": "sandbox", "io.containerd.restore.defer-start": "invalid"},
		{"io.containerd.restore.phase": "sandbox", "io.containerd.restore.defer-start": "true"},
	} {
		if _, _, err := parseRestoreAnnotations(annotations); !errdefs.IsInvalidArgument(err) {
			t.Fatalf("error = %v, want invalid argument", err)
		}
	}
}
