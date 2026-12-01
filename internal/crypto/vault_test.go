// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package crypto

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testKeyHex is a 256-bit key as `secret create-key` writes it.
const testKeyHex = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"

func testKey(t *testing.T) []byte {
	t.Helper()
	k, err := hex.DecodeString(testKeyHex)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestNewVault(t *testing.T) {
	if _, err := NewVault(make([]byte, KeySize)); err != nil {
		t.Fatalf("a 32-byte key: %v", err)
	}
	for _, n := range []int{0, 16, 31, 33} {
		if _, err := NewVault(make([]byte, n)); err == nil {
			t.Errorf("a %d-byte key was accepted", n)
		}
	}
}

// noKeySources runs the test in an empty directory without the environment
// variable, so that only what the test names is a source of the key.
func noKeySources(t *testing.T) string {
	t.Helper()
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", "")
	dir := t.TempDir()
	t.Chdir(dir)
	return dir
}

func TestResolveMasterKey(t *testing.T) {
	want := testKey(t)
	b64 := base64.StdEncoding.EncodeToString(want)

	t.Run("the flag", func(t *testing.T) {
		noKeySources(t)
		got, err := ResolveMasterKey(testKeyHex, "")
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("got %x, %v", got, err)
		}
	})
	t.Run("the flag before the environment", func(t *testing.T) {
		noKeySources(t)
		t.Setenv("NORCA_DEPLOYER_SECRET_KEY", "not a key")
		got, err := ResolveMasterKey(b64, "")
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("got %x, %v", got, err)
		}
	})
	t.Run("the environment before the key file", func(t *testing.T) {
		dir := noKeySources(t)
		t.Setenv("NORCA_DEPLOYER_SECRET_KEY", b64)
		got, err := ResolveMasterKey("", filepath.Join(dir, "missing.key"))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("got %x, %v", got, err)
		}
	})
	t.Run("the key file, with a line break", func(t *testing.T) {
		dir := noKeySources(t)
		path := filepath.Join(dir, "my.key")
		if err := os.WriteFile(path, []byte(testKeyHex+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := ResolveMasterKey("", path)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("got %x, %v", got, err)
		}
	})
	t.Run("the default key file", func(t *testing.T) {
		noKeySources(t)
		if err := os.WriteFile(".norca-deployer.key", []byte(testKeyHex), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := ResolveMasterKey("", "")
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("got %x, %v", got, err)
		}
	})
	t.Run("no source", func(t *testing.T) {
		noKeySources(t)
		_, err := ResolveMasterKey("", "")
		if !errors.Is(err, ErrNoMasterKey) {
			t.Fatalf("err = %v, want ErrNoMasterKey", err)
		}
	})
}

// A key that was named but cannot be used is an error of its own, never "no
// master key": the callers that run without a key would otherwise write the
// secrets unencrypted (review 2026-11-28 S1).
func TestResolveMasterKeyUnusableSourceIsNotNoKey(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, dir string) (flag, file string)
	}{
		{"a malformed flag", func(t *testing.T, _ string) (string, string) {
			return "not-a-valid-key", ""
		}},
		{"a malformed environment variable", func(t *testing.T, _ string) (string, string) {
			t.Setenv("NORCA_DEPLOYER_SECRET_KEY", "not-a-valid-key")
			return "", ""
		}},
		{"a key file that does not exist", func(t *testing.T, dir string) (string, string) {
			return "", filepath.Join(dir, "typo.key")
		}},
		{"a malformed key file", func(t *testing.T, dir string) (string, string) {
			path := filepath.Join(dir, "bad.key")
			if err := os.WriteFile(path, []byte("abc"), 0o600); err != nil {
				t.Fatal(err)
			}
			return "", path
		}},
		{"a default key file that cannot be read", func(t *testing.T, _ string) (string, string) {
			// A directory: it exists, and reading it fails on every system.
			if err := os.Mkdir(".norca-deployer.key", 0o700); err != nil {
				t.Fatal(err)
			}
			return "", ""
		}},
		{"a malformed default key file", func(t *testing.T, _ string) (string, string) {
			if err := os.WriteFile(".norca-deployer.key", []byte("abc"), 0o600); err != nil {
				t.Fatal(err)
			}
			return "", ""
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := noKeySources(t)
			flag, file := tt.setup(t, dir)
			key, err := ResolveMasterKey(flag, file)
			if err == nil {
				t.Fatalf("got key %x, want an error", key)
			}
			if errors.Is(err, ErrNoMasterKey) {
				t.Fatalf("err = %v: an unusable key is reported as no key", err)
			}
		})
	}
}

func TestReadKeyFile(t *testing.T) {
	dir := noKeySources(t)
	// ReadKeyFile never falls back to the master key's sources.
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", testKeyHex)
	if err := os.WriteFile(".norca-deployer.key", []byte(testKeyHex), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadKeyFile(filepath.Join(dir, "missing.key")); err == nil {
		t.Fatal("a missing file was accepted")
	}
	path := filepath.Join(dir, "tree.key")
	if err := os.WriteFile(path, []byte(" "+testKeyHex+"\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadKeyFile(path)
	if err != nil || !bytes.Equal(got, testKey(t)) {
		t.Fatalf("got %x, %v", got, err)
	}
}

func TestParseKeyString(t *testing.T) {
	want := testKey(t)
	tests := []struct {
		name  string
		input string
		want  []byte
	}{
		{"64 hex digits", testKeyHex, want},
		{"upper case hex", strings.ToUpper(testKeyHex), want},
		{"base64 of 32 bytes", base64.StdEncoding.EncodeToString(want), want},
		{"surrounding space", "  " + testKeyHex + "\n", want},
		{"32 raw characters", "abcdefghijklmnopqrstuvwxyz-_.!@#", []byte("abcdefghijklmnopqrstuvwxyz-_.!@#")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseKeyString(tt.input)
			if err != nil || !bytes.Equal(got, tt.want) {
				t.Fatalf("got %x, %v; want %x", got, err, tt.want)
			}
		})
	}

	for _, bad := range []string{"", "abc", testKeyHex[:62], testKeyHex + "00"} {
		if _, err := parseKeyString(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// 32 hex digits are a 128-bit key written in hex, not 32 raw characters: as
// raw bytes they would be a key of 16 bytes of entropy taken without a word
// (review 2026-11-28 S8.11).
func TestParseKeyStringRefusesHalfLengthHex(t *testing.T) {
	for _, s := range []string{testKeyHex[:32], strings.ToUpper(testKeyHex[:32])} {
		key, err := parseKeyString(s)
		if err == nil {
			t.Fatalf("%q was taken as the key %x", s, key)
		}
		if !strings.Contains(err.Error(), "64 hex digits") {
			t.Fatalf("err = %v, want it to name the length of a hex key", err)
		}
	}
}

// A key of 32 hex digits (openssl rand -hex 16) was taken as its 32 raw
// characters before it was refused, so secrets may be encrypted with it. The
// error says how to keep using it: its base64 form, which is the same 32
// bytes, and how to make that form; the key itself is not in the error
// (review of fix/review-2026-12-01, item A8).
func TestHalfLengthHexKeyKeepsWorkingAsBase64(t *testing.T) {
	old := testKeyHex[:32]
	_, err := parseKeyString(old)
	if err == nil {
		t.Fatal("32 hex digits were taken")
	}
	for _, want := range []string{"base64", "printf '%s'", "ToBase64String"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not say how to keep the key (%q): %v", want, err)
		}
	}
	if strings.Contains(err.Error(), old) {
		t.Fatalf("the error shows the key: %v", err)
	}
	key, err := parseKeyString(base64.StdEncoding.EncodeToString([]byte(old)))
	if err != nil || string(key) != old {
		t.Fatalf("the base64 form is not the key used before: %q, %v", key, err)
	}
}

func TestGenerateMasterKey(t *testing.T) {
	hexKey, raw, err := GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != KeySize || hex.EncodeToString(raw) != hexKey {
		t.Fatalf("hex %q does not encode the %d-byte key %x", hexKey, len(raw), raw)
	}
	parsed, err := parseKeyString(hexKey)
	if err != nil || !bytes.Equal(parsed, raw) {
		t.Fatalf("the generated key does not parse back: %x, %v", parsed, err)
	}
	other, _, err := GenerateMasterKey()
	if err != nil || other == hexKey {
		t.Fatalf("two keys are the same: %q (%v)", other, err)
	}
}

func TestVaultEncryptDecrypt(t *testing.T) {
	v, err := NewVault(testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, plain := range []string{"", "s3cret", "line\nbreak", strings.Repeat("x", 4096)} {
		enc, err := v.Encrypt(plain)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(enc, EncryptedPrefix) {
			t.Fatalf("%q has no prefix", enc)
		}
		if plain != "" && strings.Contains(enc, plain) {
			t.Fatalf("%q contains the plain text", enc)
		}
		got, err := v.Decrypt(enc)
		if err != nil || got != plain {
			t.Fatalf("Decrypt = %q, %v; want %q", got, err, plain)
		}
		// Surrounding space, as in a YAML value, is ignored.
		if got, err := v.Decrypt(" " + enc + "\n"); err != nil || got != plain {
			t.Fatalf("Decrypt with space = %q, %v", got, err)
		}
	}

	a, _ := v.Encrypt("same")
	b, _ := v.Encrypt("same")
	if a == b {
		t.Fatal("two encryptions of one value are equal: the nonce is not random")
	}
}

func TestVaultDecryptErrors(t *testing.T) {
	v, err := NewVault(testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	enc, err := v.Encrypt("s3cret")
	if err != nil {
		t.Fatal(err)
	}

	otherKey := testKey(t)
	otherKey[0] ^= 0xff
	other, err := NewVault(otherKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Decrypt(enc); err == nil {
		t.Error("a value was decrypted with another key")
	}

	payload, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(enc, EncryptedPrefix))
	if err != nil {
		t.Fatal(err)
	}
	payload[len(payload)-1] ^= 0x01
	tampered := EncryptedPrefix + base64.StdEncoding.EncodeToString(payload)

	for name, value := range map[string]string{
		"no prefix":     "s3cret",
		"bad base64":    EncryptedPrefix + "%%%",
		"too short":     EncryptedPrefix + base64.StdEncoding.EncodeToString([]byte("short")),
		"tampered data": tampered,
	} {
		if _, err := v.Decrypt(value); err == nil {
			t.Errorf("%s: %q was decrypted", name, value)
		}
	}
}

func TestVaultResolveSecret(t *testing.T) {
	v, err := NewVault(testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := v.ResolveSecret("plain"); err != nil || got != "plain" {
		t.Fatalf("a plain value: %q, %v", got, err)
	}
	enc, err := v.Encrypt("s3cret")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := v.ResolveSecret(enc); err != nil || got != "s3cret" {
		t.Fatalf("an encrypted value: %q, %v", got, err)
	}
	if _, err := v.ResolveSecret(EncryptedPrefix + "%%%"); err == nil {
		t.Fatal("a broken encrypted value was passed through")
	}
}
