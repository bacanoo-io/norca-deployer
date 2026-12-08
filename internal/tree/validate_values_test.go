// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/values"
)

// envOf returns the value of RIGGER_VAR_<name> in env, and whether it is
// there.
func envOf(env []string, name string) (string, bool) {
	var v string
	found := false
	for _, kv := range env {
		if rest, ok := strings.CutPrefix(kv, "RIGGER_VAR_"+name+"="); ok {
			v, found = rest, true
		}
	}
	return v, found
}

// nospace drops the white space of s.
func nospace(s string) string { return strings.Join(strings.Fields(s), "") }

// rigger stack validate is given a value for each variable the build
// made (a resolved secret, a decrypted KV value): they have no default,
// and without a value the validation failed. The values are placeholders,
// never the secrets (doc/errors.md 4.3). They go in the environment of
// rigger (RIGGER_VAR_<name>), not in a file: rigger then validates the
// stack with each of its value files, as without values.
func TestRiggerValidateCommandGivesTheGeneratedVariables(t *testing.T) {
	t.Setenv("RIGGER_VAR_stray", "of the shell")
	decl := []byte(`variable "workbook_secret_1" {
  type      = string
  sensitive = true
}
variable "kv_value_1" {
  type = string
}
`)
	s := &Stack{Name: "platform", Files: map[string][]byte{"secrets.hcl": decl},
		Values:    map[string]any{"workbook_secret_1": "s3cr3t", "kv_value_1": "plain"},
		Sensitive: []string{"s3cr3t"}, stackVars: []string{"workbook_secret_1"}, plainVars: []string{"kv_value_1"}}

	args, env, err := riggerValidateCommand(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	if args[0] != "stack" || args[1] != "validate" || slices.Contains(args, "--values") {
		t.Fatalf("args %q", args)
	}
	for _, name := range []string{"workbook_secret_1", "kv_value_1"} {
		if v, ok := envOf(env, name); !ok || v != placeholderValue {
			t.Errorf("RIGGER_VAR_%s = %q, %t; want the placeholder", name, v, ok)
		}
	}
	if strings.Contains(strings.Join(env, "\n"), "s3cr3t") {
		t.Fatal("a secret in the environment of rigger")
	}
	// The servers see no variable of the shell of the deployer.
	if _, ok := envOf(env, "stray"); ok {
		t.Error("RIGGER_VAR_stray of the shell reaches rigger")
	}
	if !slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(strings.ToUpper(kv), "PATH=") }) {
		t.Error("the environment of rigger lost PATH")
	}
}

// A written stack: rigger reads values/default.vars.hcl itself, so a value
// as it is there is not given again. A value of the run, or one a value
// form gave, is given as it is, typed; in a value that holds a secret only
// the secret is a placeholder, so an object stays an object.
func TestRiggerValidateCommandGivesTheValuesRiggerCannotRead(t *testing.T) {
	file := []byte("replicas = 3\nimage_tag = \"1.2\"\ndb = { user = \"app\", password = \"!enc:x\" }\n")
	vals, err := values.ParseVars(file, "default.vars.hcl")
	if err != nil {
		t.Fatal(err)
	}
	vals["image_tag"] = "1.3" // of the run
	vals["db"] = map[string]any{"user": "app", "password": "s3cr3t"}
	vals["zones"] = []any{"a", "b"} // of the run
	decl := []byte(`variable "replicas" {
  type = number
}
variable "image_tag" {
  type = string
}
variable "zones" {}
variable "db" {
  sensitive = true
}
`)
	s := &Stack{Name: "app", Files: map[string][]byte{defaultValuesFile: file, "variables.hcl": decl}, Values: vals, Sensitive: []string{"s3cr3t"}}

	_, env, err := riggerValidateCommand(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := envOf(env, "replicas"); ok {
		t.Errorf("RIGGER_VAR_replicas = %q: rigger reads it from the file", v)
	}
	if v, _ := envOf(env, "image_tag"); v != "1.3" {
		t.Errorf("RIGGER_VAR_image_tag = %q, want 1.3", v)
	}
	if v, _ := envOf(env, "zones"); nospace(v) != `["a","b"]` {
		t.Errorf("RIGGER_VAR_zones = %q, want a list", v)
	}
	db, _ := envOf(env, "db")
	if got := nospace(db); !strings.Contains(got, `password="`+placeholderValue+`"`) || !strings.Contains(got, `user="app"`) ||
		!strings.HasPrefix(got, "{") {
		t.Errorf("RIGGER_VAR_db = %q, want the object with the password a placeholder", db)
	}
	if strings.Contains(strings.Join(env, "\n"), "s3cr3t") {
		t.Fatal("a secret in the environment of rigger")
	}
}

// rigger reads RIGGER_VAR_<name> as it reads --var: the text of a string,
// number or bool variable as it is, that of another variable (without a
// type, any, a list, an object) as HCL. A text for a variable without a
// type is given quoted, or rigger reads "1.2" as a number and "true" as a
// bool; a number is written as HCL writes it (1000000, not 1e+06).
func TestRiggerValidateCommandGivesValuesAsRiggerReadsThem(t *testing.T) {
	decl := []byte(`variable "tag" {}
variable "name" {
  type = string
}
variable "num" {
  type = number
}
variable "big" {}
variable "flag" {
  type = bool
}
`)
	s := &Stack{Name: "app", Files: map[string][]byte{"variables.hcl": decl},
		Values: map[string]any{"tag": "1.2", "name": "1.2", "num": 4, "big": float64(1e6), "flag": true}}

	_, env, err := riggerValidateCommand(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"tag": `"1.2"`, "name": "1.2", "big": "1000000", "flag": "true"} {
		if v, ok := envOf(env, name); !ok || v != want {
			t.Errorf("RIGGER_VAR_%s = %q, %t; want %q", name, v, ok, want)
		}
	}
	if v, _ := envOf(env, "num"); v != "4" {
		t.Errorf("RIGGER_VAR_num = %q, want 4", v)
	}
}

// A null is given as the servers get it, as a null: rigger takes a null it
// is given, not the default. The environment holds a null for a variable
// that is no string, number or bool; for one that is, rigger reads any text
// as that text, so the stack gets a values file of the values the servers
// get (the secrets placeholders), in place of the environment.
func TestRiggerValidateCommandGivesANull(t *testing.T) {
	decl := []byte(`variable "zones" {}
variable "t" {
  type = string
}
variable "image" {
  type = string
}
variable "password" {
  type      = string
  sensitive = true
}
`)
	s := &Stack{Name: "app", Files: map[string][]byte{"variables.hcl": decl},
		Values: map[string]any{"zones": nil, "image": "x"}}
	args, env, err := riggerValidateCommand(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := envOf(env, "zones"); !ok || v != "null" || slices.Contains(args, "--values") {
		t.Errorf("RIGGER_VAR_zones = %q, %t (args %q); want null in the environment", v, ok, args)
	}

	s.Values = map[string]any{"zones": nil, "t": nil, "image": "x", "password": "s3cr3t"}
	s.Sensitive = []string{"s3cr3t"}
	args, env, err = riggerValidateCommand(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(args, "--values")
	if i < 0 {
		t.Fatalf("args %q: want a values file for the null of t", args)
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "RIGGER_VAR_") {
			t.Errorf("%s in the environment beside the values file", kv)
		}
	}
	data, err := os.ReadFile(args[i+1])
	if err != nil {
		t.Fatal(err)
	}
	got := nospace(string(data))
	for _, want := range []string{"t=null", "zones=null", `image="x"`, `password="` + placeholderValue + `"`} {
		if !strings.Contains(got, want) {
			t.Errorf("no %s in the values file:\n%s", want, data)
		}
	}
	if strings.Contains(string(data), "s3cr3t") {
		t.Fatalf("a secret on disk:\n%s", data)
	}
}

// rigger reads any text of a string, number or bool variable as that
// text, so a list or an object given to one passed validate, and the
// servers, which get the JSON value, refuse it: the deployer names it.
func TestRiggerValidateCommandRefusesACollectionForAPrimitive(t *testing.T) {
	decl := []byte(`variable "tag" {
  type = string
}
variable "tags" {}
`)
	for _, v := range []any{[]any{"a"}, map[string]any{"a": 1}} {
		s := &Stack{Name: "app", Files: map[string][]byte{"variables.hcl": decl}, Values: map[string]any{"tag": v, "tags": v}}
		_, _, err := riggerValidateCommand(t.TempDir(), s)
		if err == nil || !strings.Contains(err.Error(), "value tag") || !strings.Contains(err.Error(), "string") {
			t.Errorf("%v: err = %v, want the value of tag refused", v, err)
		}
	}
}

// A secret that is the whole value of a number or bool variable (port =
// "!env:PORT") gets a placeholder of its type, 0 or false: the text
// placeholder failed "must be a number". A secret of a string variable
// keeps the text placeholder.
func TestRiggerValidateCommandGivesAPlaceholderOfTheType(t *testing.T) {
	decl := []byte(`variable "port" {
  type      = number
  sensitive = true
}
variable "on" {
  type      = bool
  sensitive = true
}
variable "password" {
  type      = string
  sensitive = true
}
`)
	s := &Stack{Name: "app", Files: map[string][]byte{"variables.hcl": decl},
		Values:    map[string]any{"port": "8080", "on": "true", "password": "s3cr3t"},
		Sensitive: []string{"8080", "true", "s3cr3t"}}
	_, env, err := riggerValidateCommand(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"port": "0", "on": "false", "password": placeholderValue} {
		if v, _ := envOf(env, name); v != want {
			t.Errorf("RIGGER_VAR_%s = %q, want %q", name, v, want)
		}
	}
}

// The placeholder of a secret number or bool would pass any text, so the
// deployer checks the secret itself, as rigger converts it, and names the
// value without the secret: PORT=abc failed only on the servers.
func TestRiggerValidateCommandChecksASecretOfAType(t *testing.T) {
	decl := []byte(`variable "port" {
  type      = number
  sensitive = true
}
variable "on" {
  type      = bool
  sensitive = true
}
`)
	for _, tc := range []struct {
		port, on string
		bad      string
	}{
		{port: "8080", on: "true"},
		{port: "1.5e3", on: "false"},
		{port: "abc", on: "true", bad: "port"},
		{port: "8080", on: "yes", bad: "on"},
	} {
		s := &Stack{Name: "app", Files: map[string][]byte{"variables.hcl": decl},
			Values: map[string]any{"port": tc.port, "on": tc.on}, Sensitive: []string{tc.port, tc.on}}
		_, _, err := riggerValidateCommand(t.TempDir(), s)
		switch {
		case tc.bad == "" && err != nil:
			t.Errorf("%s, %s: %v", tc.port, tc.on, err)
		case tc.bad != "" && (err == nil || !strings.Contains(err.Error(), "value "+tc.bad)):
			t.Errorf("%s, %s: err = %v, want value %s refused", tc.port, tc.on, err, tc.bad)
		case err != nil && (strings.Contains(err.Error(), "abc") || strings.Contains(err.Error(), "yes")):
			t.Errorf("the secret in the error: %v", err)
		}
	}
}

// rigger refuses a number of more than 1000 digits after it converts a
// value (MaxNumberDigits), and the servers do so with the secret; one that
// is infinite has no digits to write. The check of a secret number does as
// they do.
func TestRiggerValidateCommandChecksTheDigitsOfASecretNumber(t *testing.T) {
	decl := []byte(`variable "n" {
  type      = number
  sensitive = true
}
`)
	digits := func(n int) string { return "1" + strings.Repeat("0", n-1) }
	for secret, ok := range map[string]bool{
		"8080": true, digits(1000): true, "0." + strings.Repeat("0", 998) + "1": true,
		digits(1001): false, "1e2000": false, "1e-2000": false, "Inf": false, "-inf": false,
	} {
		s := &Stack{Name: "app", Files: map[string][]byte{"variables.hcl": decl},
			Values: map[string]any{"n": secret}, Sensitive: []string{secret}}
		_, _, err := riggerValidateCommand(t.TempDir(), s)
		if (err == nil) != ok {
			t.Errorf("%.20s…: err = %v, want accepted %t", secret, err, ok)
		}
	}
}

// rigger takes an infinite number and fails only where a stack writes it;
// one over the bound of digits it refuses: the errors say which.
func TestRiggerValidateCommandSaysWhyASecretNumberIsRefused(t *testing.T) {
	decl := []byte(`variable "n" {
  type      = number
  sensitive = true
}
`)
	for secret, want := range map[string]string{"Inf": "infinite", "1e2000": "1000 digits"} {
		s := &Stack{Name: "app", Files: map[string][]byte{"variables.hcl": decl},
			Values: map[string]any{"n": secret}, Sensitive: []string{secret}}
		_, _, err := riggerValidateCommand(t.TempDir(), s)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", secret, err, want)
		}
		if err != nil && secret == "Inf" && strings.Contains(err.Error(), "does not take") {
			t.Errorf("Inf: %v: rigger takes an infinite number", err)
		}
	}
}
