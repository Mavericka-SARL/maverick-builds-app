package secretbox

import (
	"errors"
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

// Changing the key: with the old one as the previous key every value still
// opens, Reseal moves each to the new key once, and a value neither opens
// says it has to be entered again.
func TestKeyChange(t *testing.T) {
	a, b, c := strings.Repeat("a", MinKeyLength), strings.Repeat("b", MinKeyLength), strings.Repeat("c", MinKeyLength)
	t.Setenv(LegacyEnvVar, "")
	t.Setenv(PreviousEnvVar, "")
	t.Setenv(EnvVar, a)
	underA, _ := Encrypt("sk-under-a")
	t.Setenv(EnvVar, c)
	underC, _ := Encrypt("sk-under-c")

	t.Setenv(EnvVar, b)
	if _, err := Decrypt(underA); err == nil {
		t.Fatal("a value sealed under another key opened without the previous key")
	}
	if _, changed, err := Reseal(underA); changed || !errors.Is(err, ErrNoKeyOpens) {
		t.Errorf("Reseal without the previous key: changed=%v %v", changed, err)
	}
	t.Setenv(PreviousEnvVar, a)
	if !HasPrevious() || CheckKey(false) != nil {
		t.Fatalf("the previous key is not taken: %v", CheckKey(false))
	}
	if back, err := Decrypt(underA); err != nil || back != "sk-under-a" {
		t.Fatalf("under the previous key: %q %v", back, err)
	}
	moved, changed, err := Reseal(underA)
	if err != nil || !changed || moved == underA {
		t.Fatalf("Reseal: changed=%v %v", changed, err)
	}
	if again, changed, err := Reseal(moved); err != nil || changed || again != moved {
		t.Errorf("a second Reseal: changed=%v %v", changed, err)
	}
	if _, err := Decrypt(underC); !errors.Is(err, ErrNoKeyOpens) {
		t.Errorf("a value neither key opens: %v, want ErrNoKeyOpens", err)
	}
	if _, changed, err := Reseal(underC); changed || !errors.Is(err, ErrNoKeyOpens) {
		t.Errorf("Reseal of a value neither key opens: changed=%v %v", changed, err)
	}
	if plain, changed, err := Reseal("not-sealed"); plain != "not-sealed" || changed || err != nil {
		t.Errorf("Reseal of a plain value: %q %v %v", plain, changed, err)
	}

	t.Setenv(PreviousEnvVar, "")
	if back, err := Decrypt(moved); err != nil || back != "sk-under-a" {
		t.Errorf("after the previous key is removed: %q %v", back, err)
	}
	t.Setenv(PreviousEnvVar, b)
	if err := CheckKey(false); err == nil || !strings.Contains(err.Error(), PreviousEnvVar) {
		t.Errorf("the previous key equal to the key: %v", err)
	}
}
