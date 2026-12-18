// Package secretbox is how the platform stores a credential a tenant hands
// it — an AI provider key, a Google service account's private key, an OAuth
// refresh token — so that a copy of the database is not a copy of the
// credential. AES-256-GCM under a key derived from SECRETS_ENCRYPTION_KEY
// (the older AI_KEY_ENCRYPTION_SECRET is still honoured, since deployments
// set it before the box held more than AI keys).
//
// Without a key the box runs in plaintext mode, so a developer's stack
// works with no setup. Everywhere else the gateway refuses to start
// (CheckKey). Encrypted values carry Prefix; values without it are read back
// as they are, and the gateway encrypts those it finds when it starts
// (gateway.EncryptStoredSecrets).
package secretbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"strings"
)

// Prefix marks a value Encrypt sealed.
const Prefix = "enc:v1:"

// MinKeyLength is the shortest key CheckKey accepts. The key is hashed, not
// stretched, so a short one could be guessed from a copy of the database.
const MinKeyLength = 32

// EnvVar names the key's environment variable; LegacyEnvVar the one it
// replaced.
const (
	EnvVar       = "SECRETS_ENCRYPTION_KEY"
	LegacyEnvVar = "AI_KEY_ENCRYPTION_SECRET"
)

func key() []byte {
	secret := os.Getenv(EnvVar)
	if secret == "" {
		secret = os.Getenv(LegacyEnvVar)
	}
	if secret == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

// CheckKey reports why this process must not run with the key it was given:
// none is set, or it is too short. In dev mode anything goes.
func CheckKey(devMode bool) error {
	if devMode {
		return nil
	}
	name, secret := EnvVar, os.Getenv(EnvVar)
	if secret == "" {
		name, secret = LegacyEnvVar, os.Getenv(LegacyEnvVar)
	}
	if secret == "" {
		return fmt.Errorf("%s is not set: AI provider keys and the license key would be stored unencrypted. Generate one with `openssl rand -hex 32` and keep a copy apart from the database backups", EnvVar)
	}
	if len(secret) < MinKeyLength {
		return fmt.Errorf("%s is shorter than %d characters. Generate one with `openssl rand -hex 32`; values stored under the old key have to be entered again", name, MinKeyLength)
	}
	return nil
}

// Configured reports whether a key is set — whether Encrypt encrypts.
func Configured() bool { return key() != nil }

// Encrypt seals plain; without a key it returns plain unchanged.
func Encrypt(plain string) (string, error) {
	k := key()
	if k == nil || plain == "" {
		return plain, nil
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return "", fmt.Errorf("encrypt secret: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("encrypt secret: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("encrypt secret: %w", err)
	}
	return Prefix + base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte(plain), nil)), nil
}

// Decrypt reverses Encrypt; a value without the prefix is returned as it is.
func Decrypt(stored string) (string, error) {
	if !strings.HasPrefix(stored, Prefix) {
		return stored, nil
	}
	k := key()
	if k == nil {
		return "", fmt.Errorf("the value is encrypted but %s is not set", EnvVar)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, Prefix))
	if err != nil {
		return "", fmt.Errorf("decrypt secret: %w", err)
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return "", fmt.Errorf("decrypt secret: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("decrypt secret: %w", err)
	}
	if len(raw) < gcm.NonceSize() {
		return "", fmt.Errorf("decrypt secret: ciphertext too short")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return "", fmt.Errorf("decrypt secret: %w", err)
	}
	return string(plain), nil
}
