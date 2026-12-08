// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/values"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
)

// CheckSyntax parses every HCL file of the built stacks: a file that is no
// HCL is found with its file, line and column before any stack is planned
// (design §7.8, stage A check 1). The full evaluation is the servers' plan,
// or rigger stack validate offline (RiggerValidate).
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
				errs = append(errs, fmt.Errorf("stack %s: %w", s.Name, diags))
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

// RiggerValidate runs the installed rigger program (rigger stack validate)
// on each stack, written to a temporary directory (design G23), with the
// values of the stack (riggerValidateCommand): the variables the build made
// and a value that holds a secret get placeholders.
func RiggerValidate(ctx context.Context, rigger string, stacks []*Stack) error {
	if rigger == "" {
		rigger = "rigger"
	}

	bin, err := exec.LookPath(rigger)
	if err != nil {
		return fmt.Errorf("--rigger needs the rigger program: %w", err)
	}

	dir, err := os.MkdirTemp("", "norca-workbook-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	if err := WriteStacks(dir, stacks); err != nil {
		return err
	}

	var errs []error

	for _, s := range stacks {
		var out bytes.Buffer

		args, env, err := riggerValidateCommand(dir, s)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = env
		cmd.Stdout, cmd.Stderr = &out, &out

		if err := cmd.Run(); err != nil {
			errs = append(errs, fmt.Errorf("stack %s: rigger stack validate: %w\n%s", s.Name, err, strings.TrimSpace(out.String())))
		}
	}

	return errors.Join(errs...)
}

// placeholderValue is the value rigger stack validate is given in place of
// a secret: a variable the build made (a resolved secret, a decrypted KV
// value) or a text a value form gave, as a whole value or inside one. A
// number or bool variable gets 0 or false instead (typedPlaceholder). No
// secret goes to rigger or to disk.
const placeholderValue = "workbook-validate-placeholder"

// riggerValidateCommand is the command line and the environment of rigger
// stack validate for the stack s written under dir. The values rigger
// cannot read from the files of the stack go in its environment
// (RIGGER_VAR_<name>): the values of the run, the
// variables the build made (the resolved secrets, the decrypted KV values)
// and the values a value form gave. Without -f rigger puts them over each
// value file of the stack (values/, examples/) and validates the stack
// with each, as the servers plan it. A value as values/default.vars.hcl
// has it is not given: rigger reads it there. A null is given as null,
// as the servers get it; for a string, number or bool variable, which
// the environment cannot hold a null for, the stack gets a values file of
// all its values instead (riggerValuesFile). A secret is a placeholder,
// in place, so a value keeps its type; none reaches rigger or the disk.
func riggerValidateCommand(dir string, s *Stack) (args, env []string, err error) {
	args = []string{"stack", "validate", filepath.Join(dir, s.Name)}
	// The variables of the shell of the deployer are not those of the run.
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, riggerVarPrefix) {
			env = append(env, kv)
		}
	}
	var inFile map[string]any
	if data, ok := s.Files[defaultValuesFile]; ok {
		if inFile, err = values.ParseVars(data, defaultValuesFile); err != nil {
			return nil, nil, fmt.Errorf("stack %s: %w", s.Name, err)
		}
	}
	built := slices.Concat(s.stackVars, s.plainVars)
	primitive := primitiveVariables(s.Files)
	given := make(map[string]any, len(s.Values))
	for name, v := range s.Values {
		text, isText := v.(string)
		if slices.Contains(built, name) || isText && slices.Contains(s.Sensitive, text) {
			// The whole value: a placeholder of the type of the variable,
			// which rigger converts whatever the secret is. The secret is
			// checked here as rigger would convert it, and not named.
			if err := convertsTo(text, primitive[name]); err != nil {
				return nil, nil, fmt.Errorf("stack %s: value %s: %w", s.Name, name, err)
			}
			v = typedPlaceholder(primitive[name])
		}
		given[name] = placeholdSecrets(v, s.Sensitive)
	}
	for _, name := range slices.Sorted(maps.Keys(given)) {
		switch given[name].(type) {
		case map[string]any, []any:
			// rigger would read its text as a text; the servers refuse it.
			if typ := primitive[name]; typ != "" {
				return nil, nil, fmt.Errorf("stack %s: value %s: a list or an object for a variable of type %s", s.Name, name, typ)
			}
		}
	}
	for name, v := range given {
		if v == nil && primitive[name] != "" {
			// rigger reads any text of a string, number or bool variable
			// as that text: a null goes in a values file of the values.
			path, err := riggerValuesFile(dir, s.Name, given)
			if err != nil {
				return nil, nil, fmt.Errorf("stack %s: %w", s.Name, err)
			}
			return append(args, "--values", path), env, nil
		}
	}
	for _, name := range slices.Sorted(maps.Keys(given)) {
		if fv, ok := inFile[name]; ok && reflect.DeepEqual(fv, s.Values[name]) {
			continue
		}
		text, err := riggerVarText(given[name], primitive[name] != "")
		if err != nil {
			return nil, nil, fmt.Errorf("stack %s: value %s: %w", s.Name, name, err)
		}
		env = append(env, riggerVarPrefix+name+"="+text)
	}
	return args, env, nil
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

// riggerValuesFile writes the values of the stack name, as the servers get
// them (the secrets placeholders), to a values file next to its directory
// under dir, for a null that the environment cannot hold. rigger then
// validates the stack with these values only, not with each value file.
func riggerValuesFile(dir, name string, given map[string]any) (string, error) {
	f := hclwrite.NewEmptyFile()
	for _, k := range slices.Sorted(maps.Keys(given)) {
		cv, err := ctyOf(given[k])
		if err != nil {
			return "", fmt.Errorf("value %s: %w", k, err)
		}
		f.Body().SetAttributeValue(k, cv)
	}
	path := filepath.Join(dir, name+".vars.hcl")
	return path, os.WriteFile(path, f.Bytes(), 0o600)
}

// riggerVarPrefix starts the name of a variable of the environment that
// gives rigger the value of the variable <name> of a stack.
const riggerVarPrefix = "RIGGER_VAR_"

// riggerVarText is a value as rigger reads it from RIGGER_VAR_<name>, as
// it reads --var: for a string, number or bool variable (primitive) the
// text as it is, which rigger converts to the type of the variable; for
// another (without a type, any, a list, an object) an HCL expression, from
// which rigger guesses the type when there is none: a text is quoted, or
// "1.2" would be a number and "true" a bool. A number is written as HCL
// writes it (1000000, not 1e+06).
func riggerVarText(v any, primitive bool) (string, error) {
	if t, ok := v.(string); ok && primitive {
		return t, nil
	}
	cv, err := ctyOf(v)
	if err != nil {
		return "", err
	}
	if primitive && cv.Type().IsPrimitiveType() && !cv.IsNull() {
		// A number or a bool for a primitive variable: its text.
		return strings.Trim(string(hclwrite.TokensForValue(cv).Bytes()), `"`), nil
	}
	return string(hclwrite.TokensForValue(cv).Bytes()), nil
}

// primitiveVariables are the variables a stack declares (in the files of
// its directory) of the type string, number or bool, which rigger reads
// from the environment as a text, with their type.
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
