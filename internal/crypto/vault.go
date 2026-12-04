// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
)

const (
	EncryptedPrefix = "!enc:v1:aes-gcm:"
	KeySize         = 32 // AES-256 (32 bytes)
)

// ErrNoMasterKey means that no source of the master key is set: no flag, no
// environment variable, no key file and no default key file. A source that
// is set but cannot be used is another error.
var ErrNoMasterKey = errors.New("master encryption key not found (use --secret-key, --secret-key-file or NORCA_DEPLOYER_SECRET_KEY)")

// Vault manages AES-256-GCM encryption and decryption of secrets and credentials.
type Vault struct {
	key []byte
}

// NewVault creates a new Vault instance with a 32-byte key.
func NewVault(key []byte) (*Vault, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("invalid key size: %d bytes (strictly %d bytes required)", len(key), KeySize)
	}
	return &Vault{key: key}, nil
}

// defaultKeyFile is the master key that `secret create-key` writes into the
// current directory.
const defaultKeyFile = ".norca-deployer.key"

// ResolveMasterKey resolves the encryption key from available sources in
// order of precedence. It returns ErrNoMasterKey only when no source is set;
// a source that is set but cannot be read or parsed is an error of its own,
// and the later sources are not tried.
func ResolveMasterKey(keyFlag, keyFile string) ([]byte, error) {
	// 1. Direct command line flag
	if keyFlag != "" {
		return parseKeyString(keyFlag)
	}

	// 2. Environment variable
	if envKey := os.Getenv("NORCA_DEPLOYER_SECRET_KEY"); envKey != "" {
		return parseKeyString(envKey)
	}

	// 3. User specified key file
	if keyFile != "" {
		data, err := os.ReadFile(keyFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read key file (%s): %w", keyFile, err)
		}
		key, err := parseKeyString(string(data))
		if err != nil {
			return nil, fmt.Errorf("key file %s: %w", keyFile, err)
		}
		return key, nil
	}

	// 4. Local default key file
	data, err := os.ReadFile(defaultKeyFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, ErrNoMasterKey
	case err != nil:
		return nil, fmt.Errorf("failed to read key file (%s): %w", defaultKeyFile, err)
	}
	key, err := parseKeyString(string(data))
	if err != nil {
		return nil, fmt.Errorf("key file %s: %w", defaultKeyFile, err)
	}
	return key, nil
}

// ReadKeyFile reads a key from one file only: unlike ResolveMasterKey it
// never falls back to NORCA_DEPLOYER_SECRET_KEY or .norca-deployer.key, the
// master key of the node plan. A tree has a key of its own, so that a value
// encrypted for the plan can't be decrypted into a secret of a namespace
// (platform-management-design.md 13a, G28).
func ReadKeyFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read key file (%s): %w", path, err)
	}
	return parseKeyString(string(data))
}

// ParseKey parses a master key given as text, as a key file holds it (64 hex
// digits, the base64 of 32 bytes, or 32 characters): norca-gitops reads it
// from an item of a secret. The error never shows the key.
func ParseKey(s string) ([]byte, error) {
	return parseKeyString(s)
}

// errHalfLengthHexKey refuses a key of 32 hex digits. Earlier versions took
// such a key (from `openssl rand -hex 16`) as its 32 characters, so what was
// encrypted with it is decrypted with the base64 of those characters, the
// same 32 bytes. The error says how to make that form; it does not show the
// key.
var errHalfLengthHexKey = errors.New("provided key is 32 hex digits, a 128-bit key; a 256-bit key is 64 hex digits (secret create-key writes one). " +
	"A key of 32 hex digits that earlier versions accepted was used as its 32 characters: to keep decrypting what it encrypted, " +
	"give the base64 of those characters instead, the same 32 bytes: printf '%s' \"$KEY\" | base64 " +
	"(PowerShell: [Convert]::ToBase64String([Text.Encoding]::ASCII.GetBytes($KEY)))")

func parseKeyString(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	// Try hex decoding
	if raw, err := hex.DecodeString(s); err == nil && len(raw) == KeySize {
		return raw, nil
	}
	// Try base64 decoding
	if raw, err := base64.StdEncoding.DecodeString(s); err == nil && len(raw) == KeySize {
		return raw, nil
	}
	// Raw 32 character string; 32 hex digits are a 128-bit key in hex, never
	// the raw bytes of a 256-bit key.
	if len(s) == KeySize {
		if _, err := hex.DecodeString(s); err == nil {
			return nil, errHalfLengthHexKey
		}
		return []byte(s), nil
	}
	return nil, fmt.Errorf("provided key has invalid format (32-byte hex or base64 string required)")
}

// GenerateMasterKey creates a new random 32-byte AES key in hex format.
func GenerateMasterKey() (string, []byte, error) {
	key := make([]byte, KeySize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return "", nil, err
	}
	return hex.EncodeToString(key), key, nil
}

// Encrypt encrypts a plaintext string with AES-256-GCM and returns the inline prefixed string.
func (v *Vault) Encrypt(plaintext string) (string, error) {
	block, err := aes.NewCipher(v.key)
	if err != nil {
		return "", err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}

	ciphertext := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return EncryptedPrefix + base64.StdEncoding.EncodeToString(ciphertext), nil
}

// Decrypt decodes an inline encrypted string back to plaintext.
func (v *Vault) Decrypt(encoded string) (string, error) {
	clean := strings.TrimSpace(encoded)
	if !strings.HasPrefix(clean, EncryptedPrefix) {
		return "", fmt.Errorf("value does not match encrypted prefix (%s...)", EncryptedPrefix)
	}

	payload := strings.TrimPrefix(clean, EncryptedPrefix)
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return "", fmt.Errorf("invalid base64 content: %w", err)
	}

	block, err := aes.NewCipher(v.key)
	if err != nil {
		return "", err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	nonceSize := gcm.NonceSize()
	if len(data) < nonceSize {
		return "", errors.New("ciphertext too short")
	}

	nonce, ciphertext := data[:nonceSize], data[nonceSize:]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", fmt.Errorf("decryption failed (bad key or corrupted data): %w", err)
	}

	return string(plaintext), nil
}

// ResolveSecret decrypts value if prefixed, otherwise returns it unchanged.
func (v *Vault) ResolveSecret(val string) (string, error) {
	if strings.HasPrefix(strings.TrimSpace(val), EncryptedPrefix) {
		return v.Decrypt(val)
	}
	return val, nil
}
