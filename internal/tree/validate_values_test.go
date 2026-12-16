// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/values"
)

// The stack is validated with a value for each variable the build made (a
// resolved secret, a decrypted KV value): they have no default, and
// without a value the validation failed. The values are placeholders,
// never the secrets (doc/errors.md 4.3).
func TestValidateValuesGivesTheGeneratedVariables(t *testing.T) {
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

	vals, err := validateValues(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"workbook_secret_1", "kv_value_1"} {
		if v := vals[name]; v != placeholderValue {
			t.Errorf("%s = %v; want the placeholder", name, v)
		}
	}
	if data, _ := json.Marshal(vals); strings.Contains(string(data), "s3cr3t") {
		t.Fatal("a secret in the values of the validation")
	}
}

// A written stack: the validation reads values/default.vars.hcl itself, so
// a value as it is there is not given again. A value of the run, or one a
// value form gave, is given as it is, typed; in a value that holds a
// secret only the secret is a placeholder, so an object stays an object.
// A null stays a null.
func TestValidateValuesGivesTheValuesTheFilesDoNotHold(t *testing.T) {
	file := []byte("replicas = 3\nimage_tag = \"1.2\"\ndb = { user = \"app\", password = \"!enc:x\" }\n")
	vals, err := values.ParseVars(file, "default.vars.hcl")
	if err != nil {
		t.Fatal(err)
	}
	vals["image_tag"] = "1.3" // of the run
	vals["db"] = map[string]any{"user": "app", "password": "s3cr3t"}
	vals["zones"] = []any{"a", "b"} // of the run
	vals["none"] = nil
	s := &Stack{Name: "app", Files: map[string][]byte{defaultValuesFile: file}, Values: vals, Sensitive: []string{"s3cr3t"}}

	got, err := validateValues(s)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := got["replicas"]; ok {
		t.Errorf("replicas = %v: the file holds it", v)
	}
	want := map[string]any{"image_tag": "1.3", "zones": []any{"a", "b"}, "none": nil,
		"db": map[string]any{"user": "app", "password": placeholderValue}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("values %#v, want %#v", got, want)
	}
}

// validateStack is a stack of a workbook with the variables of decl, to
// validate.
func validateStack(decl string, vals map[string]any, sensitive ...string) *Stack {
	return &Stack{Name: "app", Values: vals, Sensitive: sensitive, Files: map[string][]byte{
		"stack.hcl":     []byte("rigger {\n  name      = \"app\"\n  namespace = \"default\"\n}\n"),
		"variables.hcl": []byte(decl),
	}}
}

// The stacks are evaluated by the Rigger library of this program, as rigger
// stack validate evaluates them: no rigger program is run. A value the
// servers would refuse is refused, and a secret of the right type passes
// as its placeholder.
func TestRiggerValidateInProcess(t *testing.T) {
	t.Setenv("PATH", "")
	decl := `variable "port" {
  type = number
}
variable "tag" {
  type = string
}
variable "password" {
  type      = string
  sensitive = true
}
`
	packer := gitops.NewPacker(gitops.Sources{})

	ok := validateStack(decl, map[string]any{"port": 8080, "tag": "1.2", "password": "s3cr3t"}, "s3cr3t")
	if err := RiggerValidate(t.Context(), packer, []*Stack{ok}); err != nil {
		t.Fatalf("a valid stack: %v", err)
	}

	for name, vals := range map[string]map[string]any{
		"a text for a number":   {"port": "abc", "tag": "x", "password": "s3cr3t"},
		"a list for a string":   {"port": 1, "tag": []any{"a"}, "password": "s3cr3t"},
		"no value for a string": {"port": 1, "password": "s3cr3t"},
	} {
		err := RiggerValidate(t.Context(), packer, []*Stack{validateStack(decl, vals, "s3cr3t")})
		if err == nil || !strings.Contains(err.Error(), "stack app") {
			t.Errorf("%s: err = %v, want the stack refused", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("%s: the secret in the error: %v", name, err)
		}
	}
}

// A stack with value files is validated with each of them, the values of
// the run over them.
func TestRiggerValidateWithEachValueFile(t *testing.T) {
	decl := `variable "port" {
  type = number
}
`
	s := validateStack(decl, nil)
	s.Files["values/dev.vars.hcl"] = []byte("port = 80\n")
	s.Files["values/prod.vars.hcl"] = []byte("port = \"high\"\n")
	packer := gitops.NewPacker(gitops.Sources{})

	err := RiggerValidate(t.Context(), packer, []*Stack{s})
	if err == nil || !strings.Contains(err.Error(), "port") {
		t.Fatalf("err = %v, want the value of prod refused", err)
	}

	s.Values = map[string]any{"port": 443}
	if err := RiggerValidate(t.Context(), packer, []*Stack{s}); err != nil {
		t.Fatalf("the value of the run over each file: %v", err)
	}
}

// A secret that is the whole value of a number or bool variable (port =
// "!env:PORT") gets a placeholder of its type, 0 or false: the text
// placeholder failed "must be a number". A secret of a string variable
// keeps the text placeholder.
func TestValidateValuesGivesAPlaceholderOfTheType(t *testing.T) {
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
	vals, err := validateValues(s)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"port": "0", "on": "false", "password": placeholderValue} {
		if v := vals[name]; v != want {
			t.Errorf("%s = %v, want %q", name, v, want)
		}
	}
}

// The placeholder of a secret number or bool would pass any text, so the
// deployer checks the secret itself, as rigger converts it, and names the
// value without the secret: PORT=abc failed only on the servers.
func TestValidateValuesChecksASecretOfAType(t *testing.T) {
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
		_, err := validateValues(s)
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
func TestValidateValuesChecksTheDigitsOfASecretNumber(t *testing.T) {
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
		_, err := validateValues(s)
		if (err == nil) != ok {
			t.Errorf("%.20s…: err = %v, want accepted %t", secret, err, ok)
		}
	}
}

// rigger takes an infinite number and fails only where a stack writes it;
// one over the bound of digits it refuses: the errors say which.
func TestValidateValuesSaysWhyASecretNumberIsRefused(t *testing.T) {
	decl := []byte(`variable "n" {
  type      = number
  sensitive = true
}
`)
	for secret, want := range map[string]string{"Inf": "infinite", "1e2000": "1000 digits"} {
		s := &Stack{Name: "app", Files: map[string][]byte{"variables.hcl": decl},
			Values: map[string]any{"n": secret}, Sensitive: []string{secret}}
		_, err := validateValues(s)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", secret, err, want)
		}
		if err != nil && secret == "Inf" && strings.Contains(err.Error(), "does not take") {
			t.Errorf("Inf: %v: rigger takes an infinite number", err)
		}
	}
}

// The jobs of a module are not decoded here: the job decoder is Norca's,
// which norca-deployer does not link, and the servers' plan checks them.
// The rest of the stack is evaluated.
func TestRiggerValidateLeavesTheJobsToTheServers(t *testing.T) {
	s := validateStack(`variable "replicas" {
  type = number
}
`, map[string]any{"replicas": 2})
	s.Files["stack.hcl"] = append(s.Files["stack.hcl"], []byte("\nmodule \"web\" {\n  source = \"./modules/web\"\n}\n")...)
	s.Files["modules/web/metadata.hcl"] = []byte("module {\n  name    = \"web\"\n  version = \"1.0.0\"\n}\n")
	s.Files["modules/web/web.norca.hcl"] = []byte("job \"web\" {\n  group \"web\" {\n    count = 1\n  }\n}\n")
	packer := gitops.NewPacker(gitops.Sources{})

	if err := RiggerValidate(t.Context(), packer, []*Stack{s}); err != nil {
		t.Fatalf("a stack with a job: %v", err)
	}

	s.Values = map[string]any{"replicas": "many"}
	if err := RiggerValidate(t.Context(), packer, []*Stack{s}); err == nil || !strings.Contains(err.Error(), "replicas") {
		t.Fatalf("a wrong value beside a job: %v", err)
	}
}
