package tokenhash

import (
	"strings"
	"testing"
)

func TestHashAndOld(t *testing.T) {
	// echo -n token | openssl dgst -sha256, with and without -hmac "$key".
	const plain = "3c469e9d6c5875d37a43f353d4f88e61fcf812c66eee3457465a40b0da4153e0"
	t.Setenv(EnvVar, "")
	if got := Hash("token"); got != plain {
		t.Fatalf("without a key: %v", got)
	}
	if _, ok := Old("token"); ok {
		t.Error("without a key there is no old hash to tell apart")
	}

	t.Setenv(EnvVar, strings.Repeat("a", MinKeyLength))
	keyed := Hash("token")
	if !strings.HasPrefix(keyed, Prefix) || len(keyed) != len(Prefix)+64 || strings.Contains(keyed, plain) {
		t.Fatalf("keyed hash = %q", keyed)
	}
	if old, ok := Old("token"); !ok || old != plain {
		t.Errorf("Old = %q, %v; want the plain SHA-256", old, ok)
	}
	t.Setenv(EnvVar, strings.Repeat("b", MinKeyLength))
	if Hash("token") == keyed {
		t.Error("another key gives the same hash")
	}
}

func TestCheckConfig(t *testing.T) {
	long := strings.Repeat("k", MinKeyLength)
	for _, c := range []struct {
		name, key, obsolete string
		devMode             bool
		wantErr             string
	}{
		{name: "no key", wantErr: EnvVar + " is not set"},
		{name: "no key in dev mode", devMode: true},
		{name: "a short key", key: long[1:], wantErr: EnvVar + " is shorter than 32"},
		{name: "a good key", key: long},
		// An upgrade that keeps the old line in its settings still starts.
		{name: "the old switch left at accept", key: long, obsolete: "accept"},
		{name: "the old switch mistyped", key: long, obsolete: "Refuse"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(EnvVar, c.key)
			t.Setenv(ObsoleteEnvVar, c.obsolete)
			err := CheckConfig(c.devMode)
			if c.wantErr == "" && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("err = %v, want %q", err, c.wantErr)
			}
		})
	}
}
