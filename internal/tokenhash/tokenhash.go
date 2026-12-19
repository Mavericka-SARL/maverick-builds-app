// Package tokenhash is how the platform stores the bearer tokens it issues —
// personal API tokens and SCIM tokens — so that neither reading nor writing
// the database yields a working token. HMAC-SHA-256 under TOKEN_HASH_KEY,
// which is kept outside the database: whoever can insert a row but does not
// hold the key cannot compute a hash the gateway would accept.
//
// Until 2026-12 the hash was a plain SHA-256. LEGACY_TOKEN_HASHES says
// whether those rows still work: "accept" (the default) lets one in and the
// caller rewrites it to the keyed hash, "refuse" does not. While they are
// accepted a row written straight into the database is accepted too.
package tokenhash

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
)

// Prefix marks a keyed hash; a plain SHA-256 has none.
const Prefix = "h1:"

// EnvVar names the key's environment variable, LegacyEnvVar the one that
// says whether unkeyed hashes still work.
const (
	EnvVar       = "TOKEN_HASH_KEY"
	LegacyEnvVar = "LEGACY_TOKEN_HASHES"
)

// MinKeyLength is the shortest key CheckConfig accepts.
const MinKeyLength = 32

// CheckConfig reports why this process must not run with the key it was
// given. In dev mode the key may be missing.
func CheckConfig(devMode bool) error {
	switch v := os.Getenv(LegacyEnvVar); v {
	case "", "accept", "refuse":
	default:
		return fmt.Errorf("%s is %q: it is either accept or refuse", LegacyEnvVar, v)
	}
	if devMode {
		return nil
	}
	switch key := os.Getenv(EnvVar); {
	case key == "":
		return fmt.Errorf("%s is not set: API tokens could be forged by anyone who can write to the database. Generate one with `openssl rand -hex 32`", EnvVar)
	case len(key) < MinKeyLength:
		return fmt.Errorf("%s is shorter than %d characters. Generate one with `openssl rand -hex 32`", EnvVar, MinKeyLength)
	}
	return nil
}

// Hash is what the database stores for token. Without a key, which only dev
// mode allows, it is the unkeyed hash.
func Hash(token string) string {
	key := os.Getenv(EnvVar)
	if key == "" {
		return unkeyed(token)
	}
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(token))
	return Prefix + hex.EncodeToString(mac.Sum(nil))
}

// Candidates are the stored hashes token may be found under, Hash first. A
// row found under another one is to be rewritten to Hash.
func Candidates(token string) []string {
	c := []string{Hash(token)}
	if old := unkeyed(token); old != c[0] && AcceptsUnkeyed() {
		c = append(c, old)
	}
	return c
}

// AcceptsUnkeyed reports whether tokens stored before there was a key work.
func AcceptsUnkeyed() bool { return os.Getenv(LegacyEnvVar) != "refuse" }

func unkeyed(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
