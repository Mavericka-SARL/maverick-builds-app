package integration

import (
	"strings"
	"testing"
)

// A credential sealed under the previous key opens while that key is set, and
// ResealCredential moves it to the new key for the same pair only.
func TestCredentialKeyChange(t *testing.T) {
	x, y := strings.Repeat("x", 32), strings.Repeat("y", 32)
	t.Setenv("INTEGRATION_CRED_KEY", x)
	t.Setenv(PreviousCredKeyEnvVar, "")
	sealed, err := EncryptCredential([]byte("secret"), "app", "conn")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("INTEGRATION_CRED_KEY", y)
	if _, err := DecryptCredential(sealed, "app", "conn"); err == nil {
		t.Fatal("opened under another key without the previous one")
	}
	if _, changed, err := ResealCredential(sealed, "app", "conn"); changed || err == nil {
		t.Errorf("Reseal without the previous key: changed=%v %v", changed, err)
	}
	t.Setenv(PreviousCredKeyEnvVar, x)
	if b, err := DecryptCredential(sealed, "app", "conn"); err != nil || string(b) != "secret" {
		t.Fatalf("under the previous key: %q %v", b, err)
	}
	if _, err := DecryptCredential(sealed, "app", "other"); err == nil {
		t.Error("the previous key opened it for another connection")
	}
	moved, changed, err := ResealCredential(sealed, "app", "conn")
	if err != nil || !changed {
		t.Fatalf("Reseal: changed=%v %v", changed, err)
	}
	t.Setenv(PreviousCredKeyEnvVar, "")
	if b, err := DecryptCredential(moved, "app", "conn"); err != nil || string(b) != "secret" {
		t.Errorf("under the new key alone: %q %v", b, err)
	}
	if again, changed, err := ResealCredential(moved, "app", "conn"); err != nil || changed || again != moved {
		t.Errorf("a second Reseal: changed=%v %v", changed, err)
	}
}
