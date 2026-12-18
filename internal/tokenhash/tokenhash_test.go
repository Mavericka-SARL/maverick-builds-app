package tokenhash

import (
	"slices"
	"strings"
	"testing"
)

func TestHashAndCandidates(t *testing.T) {
	// echo -n token | openssl dgst -sha256, with and without -hmac "$key".
	const plain = "3c469e9d6c5875d37a43f353d4f88e61fcf812c66eee3457465a40b0da4153e0"
	t.Setenv(LegacyEnvVar, "")
	t.Setenv(EnvVar, "")
	if got := Candidates("token"); !slices.Equal(got, []string{plain}) {
		t.Fatalf("without a key: %v", got)
	}

	t.Setenv(EnvVar, strings.Repeat("a", MinKeyLength))
	keyed := Hash("token")
	if !strings.HasPrefix(keyed, Prefix) || len(keyed) != len(Prefix)+64 || strings.Contains(keyed, plain) {
		t.Fatalf("keyed hash = %q", keyed)
	}
	for mode, want := range map[string][]string{"": {keyed, plain}, "accept": {keyed, plain}, "refuse": {keyed}} {
		t.Setenv(LegacyEnvVar, mode)
		if got := Candidates("token"); !slices.Equal(got, want) {
			t.Errorf("%s=%q: %v, want %v", LegacyEnvVar, mode, got, want)
		}
	}
	t.Setenv(EnvVar, strings.Repeat("b", MinKeyLength))
	if Hash("token") == keyed {
		t.Error("another key gives the same hash")
	}
}

func TestCheckConfig(t *testing.T) {
	long := strings.Repeat("k", MinKeyLength)
	for _, c := range []struct {
		name, key, legacy string
		devMode           bool
		wantErr           string
	}{
		{name: "no key", wantErr: EnvVar + " is not set"},
		{name: "no key in dev mode", devMode: true},
		{name: "a short key", key: long[1:], wantErr: EnvVar + " is shorter than 32"},
		{name: "a good key", key: long},
		{name: "old hashes refused", key: long, legacy: "refuse"},
		{name: "a mistyped mode", key: long, legacy: "Refuse", wantErr: LegacyEnvVar},
		{name: "a mistyped mode in dev mode", legacy: "no", devMode: true, wantErr: LegacyEnvVar},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(EnvVar, c.key)
			t.Setenv(LegacyEnvVar, c.legacy)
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
