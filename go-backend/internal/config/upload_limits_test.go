package config

import (
	"path/filepath"
	"testing"
)

func TestUploadReadAndAdmissionDefaults(t *testing.T) {
	for _, settings := range []*Settings{nil, &Settings{}, Defaults()} {
		idle, total, global, perUpload := settings.EffectiveUploadLimits()
		if idle != 60 || total != 300 || global != 64 || perUpload != 4 {
			t.Fatalf("defaults: %d %d %d %d", idle, total, global, perUpload)
		}
	}
}

func TestUploadReadAndAdmissionEnvironment(t *testing.T) {
	dir := t.TempDir()
	env := append(testEnviron(dir),
		"SUPER_CLIPBOARD_UPLOAD_READ_IDLE_SECONDS=3",
		"SUPER_CLIPBOARD_UPLOAD_READ_TOTAL_SECONDS=9",
		"SUPER_CLIPBOARD_MAX_INFLIGHT_CHUNKS=8",
		"SUPER_CLIPBOARD_MAX_INFLIGHT_CHUNKS_PER_UPLOAD=2",
	)
	s, err := LoadFrom(env, filepath.Join(dir, "missing.env"))
	if err != nil {
		t.Fatal(err)
	}
	idle, total, global, perUpload := s.EffectiveUploadLimits()
	if idle != 3 || total != 9 || global != 8 || perUpload != 2 {
		t.Fatalf("limits: %d %d %d %d", idle, total, global, perUpload)
	}
	for _, variable := range []string{"UPLOAD_READ_IDLE_SECONDS", "UPLOAD_READ_TOTAL_SECONDS", "MAX_INFLIGHT_CHUNKS", "MAX_INFLIGHT_CHUNKS_PER_UPLOAD"} {
		for _, value := range []string{"0", "-1", "999999999"} {
			bad := append(testEnviron(dir), EnvPrefix+variable+"="+value)
			if _, err := LoadFrom(bad, filepath.Join(dir, "missing.env")); err == nil {
				t.Fatalf("accepted %s=%s", variable, value)
			}
		}
	}
}
