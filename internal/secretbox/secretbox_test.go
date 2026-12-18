package secretbox

import (
	"strings"
	"testing"
)

func TestRoundTripAndModes(t *testing.T) {
	t.Setenv(EnvVar, "")
	t.Setenv(LegacyEnvVar, "")
	if Configured() {
		t.Fatal("no key: must not be configured")
	}
	if v, _ := Encrypt("plain"); v != "plain" {
		t.Fatalf("plaintext mode altered the value: %q", v)
	}

	t.Setenv(LegacyEnvVar, "old-name-still-works")
	if !Configured() {
		t.Fatal("the legacy variable must still configure the box")
	}
	sealed, err := Encrypt("sk-secret")
	if err != nil || !strings.HasPrefix(sealed, Prefix) || strings.Contains(sealed, "sk-secret") {
		t.Fatalf("sealed=%q err=%v", sealed, err)
	}
	if back, err := Decrypt(sealed); err != nil || back != "sk-secret" {
		t.Fatalf("back=%q err=%v", back, err)
	}
	if back, err := Decrypt("legacy-plain"); err != nil || back != "legacy-plain" {
		t.Fatalf("legacy row: back=%q err=%v", back, err)
	}

	t.Setenv(EnvVar, "new-name-wins")
	if _, err := Decrypt(sealed); err == nil {
		t.Fatal("a value sealed under another key must not open")
	}
	t.Setenv(EnvVar, "")
	t.Setenv(LegacyEnvVar, "")
	if _, err := Decrypt(sealed); err == nil || !strings.Contains(err.Error(), EnvVar) {
		t.Fatalf("no key for an encrypted value: err=%v", err)
	}
}

func TestCheckKey(t *testing.T) {
	long := strings.Repeat("k", MinKeyLength)
	for _, c := range []struct {
		name, key, legacy string
		devMode           bool
		wantErr           string
	}{
		{name: "no key", wantErr: EnvVar + " is not set"},
		{name: "no key in dev mode", devMode: true},
		{name: "a short key", key: long[1:], wantErr: EnvVar + " is shorter than 32"},
		{name: "a short key in dev mode", key: "short", devMode: true},
		{name: "a short key under the old name", legacy: "short", wantErr: LegacyEnvVar + " is shorter than 32"},
		{name: "a good key", key: long},
		{name: "a good key under the old name", legacy: long},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(EnvVar, c.key)
			t.Setenv(LegacyEnvVar, c.legacy)
			err := CheckKey(c.devMode)
			if c.wantErr == "" && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("err = %v, want %q", err, c.wantErr)
			}
		})
	}
}
