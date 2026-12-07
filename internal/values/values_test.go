// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package values

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
)

// newRoot makes a values directory with one file, and a file outside it
// that a value must not reach.
func newRoot(t *testing.T) *os.Root {
	t.Helper()

	base := t.TempDir()
	dir := filepath.Join(base, "values")

	if err := os.MkdirAll(filepath.Join(dir, "certs"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "certs", "db-ca.pem"), []byte("CA"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(base, "outside"), []byte("secret of the host"), 0o600); err != nil {
		t.Fatal(err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = root.Close() })

	return root
}

func TestResolver_Resolve(t *testing.T) {
	t.Parallel()

	encrypted := crypto.EncryptedPrefix + "c2VjcmV0"
	full := &Resolver{
		Decrypt: func(v string) (string, error) {
			if v != encrypted {
				return "", errors.New("bad value")
			}

			return "decrypted", nil
		},
		Files: newRoot(t),
		Env:   []string{"APP_*", "DB_PASSWORD"},
		LookupEnv: func(name string) (string, bool) {
			return map[string]string{"APP_TOKEN": "tok", "NORCA_TOKEN": "mgmt"}[name], name != "APP_UNSET"
		},
	}

	tests := []struct {
		name     string
		resolver *Resolver
		in       string
		want     string
		wantErr  error
		errText  string
	}{
		{name: "plain text", resolver: &Resolver{}, in: "admin", want: "admin"},
		// A text that starts with @ is written @@ (doc/errors.md 4.12), as
		// in the plan; it needs no values directory.
		{name: "an escaped @", resolver: &Resolver{}, in: "@@daily", want: "@daily"},
		{name: "an escaped @ when files are unavailable", resolver: &Resolver{Unavailable: errors.New("no files")}, in: "@@daily", want: "@daily"},
		{name: "a generated value is left to the servers", resolver: &Resolver{}, in: "!generate:db", want: "!generate:db"},
		{name: "encrypted", resolver: full, in: encrypted, want: "decrypted"},
		{name: "encrypted with spaces around", resolver: full, in: " " + encrypted + " ", want: "decrypted"},
		{name: "encrypted without the key", resolver: &Resolver{}, in: encrypted, wantErr: ErrNoKey},
		{name: "encrypted, wrong", resolver: full, in: crypto.EncryptedPrefix + "eA==", errText: "decrypting a value"},
		{name: "an allowed variable", resolver: full, in: "!env:APP_TOKEN", want: "tok"},
		{name: "a variable not allowed", resolver: full, in: "!env:NORCA_TOKEN", wantErr: ErrEnvNotAllowed},
		{name: "no variable is allowed by default", resolver: &Resolver{}, in: "!env:APP_TOKEN", wantErr: ErrEnvNotAllowed},
		{name: "an allowed variable that is not set", resolver: full, in: "!env:APP_UNSET", errText: "not set"},
		{name: "no name", resolver: full, in: "!env:", errText: "names no environment variable"},
		{name: "a file of the values directory", resolver: full, in: "@certs/db-ca.pem", want: "CA"},
		{name: "files are refused by default", resolver: &Resolver{}, in: "@certs/db-ca.pem", wantErr: ErrNoFiles},
		{name: "a file outside the directory", resolver: full, in: "@../outside", errText: "@../outside"},
		{name: "an absolute path", resolver: full, in: "@/etc/passwd", errText: "relative to the values directory"},
		{name: "no path", resolver: full, in: "@", errText: "relative to the values directory"},
		{name: "a missing file", resolver: full, in: "@certs/none.pem", errText: "@certs/none.pem"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := tt.resolver.Resolve(tt.in)

			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("Resolve(%q) error %v, want %v", tt.in, err, tt.wantErr)
				}
			case tt.errText != "":
				if err == nil || !strings.Contains(err.Error(), tt.errText) {
					t.Fatalf("Resolve(%q) error %v, want one with %q", tt.in, err, tt.errText)
				}
			case err != nil:
				t.Fatalf("Resolve(%q): %v", tt.in, err)
			case got != tt.want:
				t.Fatalf("Resolve(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestResolver_ResolveTree(t *testing.T) {
	t.Parallel()

	r := &Resolver{Env: []string{"A"}, LookupEnv: func(string) (string, bool) { return "a", true }}

	got, err := r.ResolveTree(map[string]any{
		"plain": "x",
		"list":  []any{"!env:A", 3},
		"inner": map[string]any{"gen": "!generate:g"},
	})
	if err != nil {
		t.Fatal(err)
	}

	m, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("ResolveTree = %T, want a map", got)
	}

	inner, _ := m["inner"].(map[string]any)
	list, _ := m["list"].([]any)

	if m["plain"] != "x" || len(list) != 2 || list[0] != "a" || list[1] != 3 || inner["gen"] != "!generate:g" {
		t.Fatalf("ResolveTree = %v", got)
	}

	// The error names where the value is.
	_, err = r.ResolveTree(map[string]any{"items": []any{"ok", "!env:B"}})
	if err == nil || !strings.HasPrefix(err.Error(), "items: [1]: ") {
		t.Fatalf("ResolveTree error %v, want one that starts with the path", err)
	}
}

// Unavailable refuses the file and environment forms whatever Files and Env
// allow, and its error names neither the value nor the variable or file:
// a value of a secret can have such a form.
func TestResolver_Unavailable(t *testing.T) {
	t.Parallel()

	why := errors.New("not available in the operator; use !enc: or values_secret")
	r := &Resolver{Env: []string{"*"}, LookupEnv: func(string) (string, bool) { return "leak", true }, Unavailable: why}

	for _, v := range []string{"@secret-file-name", "!env:SECRET_NAME"} {
		got, err := r.Resolve(v)
		if !errors.Is(err, why) || got != "" {
			t.Fatalf("Resolve(%q) = %q, %v; want the refusal", v, got, err)
		}

		if strings.Contains(err.Error(), strings.TrimPrefix(strings.TrimPrefix(v, "@"), "!env:")) {
			t.Errorf("the refusal names the value: %v", err)
		}
	}

	// The other forms are untouched.
	if got, err := r.Resolve("plain"); err != nil || got != "plain" {
		t.Fatalf("a plain value: %q, %v", got, err)
	}

	if got, err := r.Resolve("!generate:g"); err != nil || got != "!generate:g" {
		t.Fatalf("a generated value: %q, %v", got, err)
	}
}

func TestIsGenerated(t *testing.T) {
	t.Parallel()

	if !IsGenerated("!generate:db") || IsGenerated("generate:db") || IsGenerated("") {
		t.Fatal("IsGenerated answers wrong")
	}
}

func TestRedact(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		text    string
		secrets []string
		want    string
	}{
		{name: "a value", text: "denied for s3cret", secrets: []string{"s3cret"}, want: "denied for <redacted>"},
		{name: "the longer one first", text: "pw=s3cret-long", secrets: []string{"s3cret", "s3cret-long"}, want: "pw=<redacted>"},
		{name: "short values stay", text: "a b c", secrets: []string{"a", "bc"}, want: "a b c"},
		{name: "nothing to hide", text: "fine", secrets: nil, want: "fine"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := Redact(tt.text, tt.secrets); got != tt.want {
				t.Fatalf("Redact(%q) = %q, want %q", tt.text, got, tt.want)
			}
		})
	}
}

// The credentials of this program are never read, whatever values.env
// allows.
func TestResolver_OwnCredentials(t *testing.T) {
	t.Parallel()

	r := &Resolver{Env: []string{"*"}, LookupEnv: func(string) (string, bool) { return "secret", true }}
	// Windows reads the environment without regard to case: norca_token
	// is NORCA_TOKEN there (doc/errors.md 1.13d).
	for _, name := range []string{"NORCA_TOKEN", "NORCA_WORKBOOK_API_TOKEN", "NORCA_DEPLOYER_SECRET_KEY", "norca_token", "Norca_Deployer_Secret_Key"} {
		if _, err := r.Resolve(EnvPrefix + name); !errors.Is(err, ErrEnvNotAllowed) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if v, err := r.Resolve(EnvPrefix + "APP_PASSWORD"); err != nil || v != "secret" {
		t.Fatalf("APP_PASSWORD: %q, %v", v, err)
	}
}
