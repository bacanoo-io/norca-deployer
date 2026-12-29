// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/hclerror"
	"github.com/bacanoo-io/norca-deployer/internal/values"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
)

// CheckSyntax parses every HCL file of the built stacks: a file that is no
// HCL is found with its file, line and column before any stack is planned
// (design §7.8, stage A check 1). The full evaluation is the servers' plan,
// or the Rigger library offline (RiggerValidate).
func CheckSyntax(stacks []*Stack) error {
	var errs []error

	for _, s := range stacks {
		for _, name := range slices.Sorted(maps.Keys(s.Files)) {
			if !strings.HasSuffix(name, ".hcl") {
				continue
			}

			// The error names the file of the workbook, not the one of
			// the generated module.
			if _, diags := hclsyntax.ParseConfig(s.Files[name], s.SourceOf(name), hcl.InitialPos); diags.HasErrors() {
				errs = append(errs, fmt.Errorf("stack %s: %w", s.Name, hclerror.First(diags)))
			}
		}
	}

	return errors.Join(errs...)
}

// WriteStacks writes each stack below out/<stack>/; the resolved secret
// values are not in the files, only in the values of a request.
func WriteStacks(out string, stacks []*Stack) error {
	for _, s := range stacks {
		for name, data := range s.Files {
			p := filepath.Join(out, s.Name, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				return err
			}

			if err := os.WriteFile(p, data, 0o600); err != nil {
				return err
			}
		}
	}

	return nil
}

// RiggerValidate evaluates each stack without a cluster with the Rigger
// library, as rigger stack validate does (design G23): with each of its
// value files and the values of the stack over them, as the servers plan
// it (validateValues). The variables the build made and a value that holds
// a secret get placeholders. The sources of the stacks are fetched with
// packer.
func RiggerValidate(ctx context.Context, packer *gitops.Packer, stacks []*Stack) error {
	var errs []error

	for _, s := range stacks {
		vals, err := validateValues(s)
		if err == nil {
			err = packer.Validate(ctx, s.Files, vals)
		}

		if err != nil {
			errs = append(errs, fmt.Errorf("stack %s: %w", s.Name, err))
		}
	}

	return errors.Join(errs...)
}

// placeholderValue is the value a stack is validated with in place of a
// secret: a variable the build made (a resolved secret, a decrypted KV
// value) or a text a value form gave, as a whole value or inside one. A
// number or bool variable gets 0 or false instead (typedPlaceholder). No
// secret reaches the validation or its errors.
const placeholderValue = "workbook-validate-placeholder"

// validateValues are the values the stack s is validated with, over each
// of its value files (values/, examples/), as the servers get them: the
// values of the run, the variables the build made (the resolved secrets,
// the decrypted KV values) and the values a value form gave. A value as
// values/default.vars.hcl has it is left out: the stack is validated with
// it from there, and not with it over another value file. A null stays a
// null. A secret is a placeholder, in place, so a value keeps its type.
func validateValues(s *Stack) (map[string]any, error) {
	var inFile map[string]any
	if data, ok := s.Files[defaultValuesFile]; ok {
		var err error
		if inFile, err = values.ParseVars(data, defaultValuesFile); err != nil {
			return nil, err
		}
	}
	built := slices.Concat(s.stackVars, s.plainVars)
	primitive := primitiveVariables(s.Files)
	given := make(map[string]any, len(s.Values))
	for name, v := range s.Values {
		if fv, ok := inFile[name]; ok && reflect.DeepEqual(fv, v) {
			continue
		}
		text, isText := v.(string)
		if slices.Contains(built, name) || isText && slices.Contains(s.Sensitive, text) {
			// The whole value: a placeholder of the type of the variable,
			// which converts whatever the secret is. The secret is checked
			// here as Rigger would convert it, and not named.
			if err := convertsTo(text, primitive[name]); err != nil {
				return nil, fmt.Errorf("value %s: %w", name, err)
			}
			v = typedPlaceholder(primitive[name])
		}
		given[name] = placeholdSecrets(v, s.Sensitive)
	}
	return given, nil
}

// typedPlaceholder is the placeholder of a secret that is the whole value
// of a variable of the type typ ("" when it is no string, number or
// bool): 0 for a number, false for a bool, the text placeholder else. A
// secret in a list or an object is the text placeholder: the types of
// its parts are not known here.
func typedPlaceholder(typ string) string {
	switch typ {
	case "number":
		return "0"
	case "bool":
		return "false"
	}
	return placeholderValue
}

// convertsTo reports whether the text of a secret converts to the type typ
// of its variable (number, bool; any other type takes a text), as rigger
// converts a value: a number within its bound of digits too; the error
// does not hold the text.
func convertsTo(text, typ string) error {
	want := map[string]cty.Type{"number": cty.Number, "bool": cty.Bool}[typ]
	if want == cty.NilType {
		return nil
	}
	v, err := convert.Convert(cty.StringVal(text), want)
	if err != nil {
		return fmt.Errorf("the secret is no %s", typ)
	}
	if want != cty.Number {
		return nil
	}
	switch n := v.AsBigFloat(); {
	case n.IsInf():
		// rigger takes it, but fails where the stack writes it.
		return errors.New("the secret is an infinite number, which a stack cannot write")
	case !riggerWritesNumber(n):
		return fmt.Errorf("the secret is a number of more than %d digits, which rigger does not take", riggerMaxDigits)
	}
	return nil
}

// riggerMaxDigits is the most digits of a number rigger takes
// (syntax.MaxNumberDigits of rigger).
const riggerMaxDigits = 1000

// riggerWritesNumber reports whether rigger takes and writes the number n,
// as its syntax.NumberText does: a finite number of at most
// riggerMaxDigits digits, the exponent read first (2^3322 is over 10^1000,
// 2^-3326 under 10^-1001), so that a number far over the bound is not
// written. rigger takes an infinite value, but cannot write one where a
// stack writes it: it is refused here too.
func riggerWritesNumber(n *big.Float) bool {
	if n.IsInf() {
		return false
	}
	if exp := n.MantExp(nil); exp > riggerMaxDigits*3322/1000 || exp < -(riggerMaxDigits+1)*3322/1000-1 {
		return false
	}
	whole, fraction, _ := strings.Cut(strings.TrimPrefix(n.Text('f', -1), "-"), ".")
	return len(strings.TrimLeft(whole, "0"))+len(fraction) <= riggerMaxDigits
}

// primitiveVariables are the variables a stack declares (in the files of
// its directory) of the type string, number or bool, with their type: the
// placeholder of a secret of one has that type (typedPlaceholder).
func primitiveVariables(files map[string][]byte) map[string]string {
	out := map[string]string{}
	for name, data := range files {
		if strings.Contains(name, "/") || !strings.HasSuffix(name, ".hcl") {
			continue
		}
		f, diags := hclsyntax.ParseConfig(data, name, hcl.InitialPos)
		if diags.HasErrors() {
			continue
		}
		body, ok := f.Body.(*hclsyntax.Body)
		if !ok {
			continue
		}
		for _, b := range body.Blocks {
			if b.Type != "variable" || len(b.Labels) != 1 || b.Body.Attributes["type"] == nil {
				continue
			}
			if root := hcl.ExprAsKeyword(b.Body.Attributes["type"].Expr); root == "string" || root == "number" || root == "bool" {
				out[b.Labels[0]] = root
			}
		}
	}
	return out
}

// placeholdSecrets returns v with each text that is a secret replaced by
// the placeholder, at any depth.
func placeholdSecrets(v any, secrets []string) any {
	switch t := v.(type) {
	case string:
		if slices.Contains(secrets, t) {
			return placeholderValue
		}
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = placeholdSecrets(e, secrets)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = placeholdSecrets(e, secrets)
		}
		return out
	}
	return v
}
