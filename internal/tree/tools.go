// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
	"gopkg.in/yaml.v3"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/hclerror"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// walkTree calls fn for every regular file of the tree below root, with its
// path relative to root (slashes); hidden files and directories (.git,
// .github, ...) are left out, as the loader leaves them.
func walkTree(root string, fn func(rel, path string) error) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path != root && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		return fn(filepath.ToSlash(rel), path)
	})
}

// FormatResult is what tree fmt found: the files it changed (or, with
// check, would change), and the files it could not parse.
type FormatResult struct {
	Changed []string
	Invalid []string
}

// Format formats the HCL files of a tree (the manifest, the native Norca
// files, the secret manifests, the written stacks and modules) in the
// canonical layout of HCL: indentation, alignment of the equals signs,
// spacing. Only whitespace changes. A file with a syntax error is left as
// it is and named, with its diagnostics in the error. With check nothing
// is written.
func Format(root string, check bool) (*FormatResult, error) {
	res := &FormatResult{}
	var diags []error
	err := walkTree(root, func(rel, path string) error {
		if !strings.HasSuffix(rel, ".hcl") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if _, d := hclsyntax.ParseConfig(src, rel, hcl.InitialPos); d.HasErrors() {
			res.Invalid = append(res.Invalid, rel)
			diags = append(diags, hclerror.First(d))
			return nil
		}
		out := hclwrite.Format(src)
		if bytes.Equal(out, src) {
			return nil
		}
		res.Changed = append(res.Changed, rel)
		if check {
			return nil
		}
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		return os.WriteFile(path, out, info.Mode().Perm()) //nolint:gosec // G703: a file found by walking the tree the operator named
	})
	if err != nil {
		return res, err
	}
	return res, errors.Join(diags...)
}

// The formats of tree convert.
const (
	ConvertHCL  = "hcl"
	ConvertYAML = "yaml"
)

// ConvertResult is what tree convert did.
type ConvertResult struct {
	From, To string
	// Warnings are what the conversion loses (the comments of the file).
	Warnings []string
}

// ConvertManifest rewrites the manifest of a tree in the other format
// (design §4): workbook.hcl to workbook.yaml or back. Only the manifest is
// rewritten, never a native Norca file. The keys and values are kept; the
// comments are not. A manifest already in the format is left alone (From
// equals To).
func ConvertManifest(root, to string) (*ConvertResult, error) {
	if to != ConvertHCL && to != ConvertYAML {
		return nil, fmt.Errorf("--to %q: hcl or yaml", to)
	}
	fsys := os.DirFS(root)
	name, format, err := manifestFile(fsys)
	if err != nil {
		return nil, err
	}
	target := manifestHCL
	if to == ConvertYAML {
		target = manifestYAML
	}
	if (format == config.FormatHCL) == (to == ConvertHCL) {
		return &ConvertResult{From: name, To: name}, nil
	}

	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		return nil, err
	}
	m := &Manifest{}
	if err := config.DecodeInto(data, format, m); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	check := *m
	if err := check.check(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}

	var out []byte
	if to == ConvertHCL {
		out = manifestHCLBytes(m)
	} else if out, err = manifestYAMLBytes(m); err != nil {
		return nil, err
	}

	res := &ConvertResult{From: name, To: target}
	if hasComments(data, format) {
		res.Warnings = append(res.Warnings, "the comments of "+name+" are not carried over to "+target)
	}

	// The new manifest first, then the old one goes: never a tree with
	// none, and a tree with both is refused by every command.
	if err := os.WriteFile(filepath.Join(root, target), out, 0o644); err != nil { //nolint:gosec // G306: the manifest is part of a repository
		return nil, err
	}
	if err := os.Remove(filepath.Join(root, name)); err != nil {
		return nil, err
	}
	return res, nil
}

// manifestHCLBytes is the manifest in HCL.
func manifestHCLBytes(m *Manifest) []byte {
	f := hclwrite.NewEmptyFile()
	body := f.Body()
	tb := body.AppendNewBlock("workbook", nil).Body()
	for _, kv := range [][2]string{{"name", m.Tree.Name}, {"version", m.Tree.Version}, {"namespace", m.Tree.Namespace}, {"environment", m.Tree.Environment}} {
		if kv[1] != "" {
			tb.SetAttributeValue(kv[0], cty.StringVal(kv[1]))
		}
	}
	if r := m.Requires; r != nil {
		body.AppendNewline()
		rb := body.AppendNewBlock("requires", nil).Body()
		for _, kv := range [][2]string{{"norca", r.Norca}, {"deployer", r.Deployer}} {
			if kv[1] != "" {
				rb.SetAttributeValue(kv[0], cty.StringVal(kv[1]))
			}
		}
	}
	for _, list := range []struct {
		name   string
		values []string
	}{{"stack_order", m.StackOrder}, {"layers", m.Layers}} {
		if len(list.values) == 0 {
			continue
		}
		vals := make([]cty.Value, 0, len(list.values))
		for _, v := range list.values {
			vals = append(vals, cty.StringVal(v))
		}
		body.AppendNewline()
		body.SetAttributeValue(list.name, cty.ListVal(vals))
	}
	return hclwrite.Format(f.Bytes())
}

// manifestYAMLBytes is the manifest in YAML, with the keys of the HCL form
// and without empty ones.
func manifestYAMLBytes(m *Manifest) ([]byte, error) {
	type treeYAML struct {
		Name        string `yaml:"name,omitempty"`
		Version     string `yaml:"version,omitempty"`
		Namespace   string `yaml:"namespace,omitempty"`
		Environment string `yaml:"environment,omitempty"`
	}
	type requiresYAML struct {
		Norca    string `yaml:"norca,omitempty"`
		Deployer string `yaml:"deployer,omitempty"`
	}
	out := struct {
		Tree       treeYAML      `yaml:"workbook"`
		Requires   *requiresYAML `yaml:"requires,omitempty"`
		StackOrder []string      `yaml:"stack_order,omitempty"`
		Layers     []string      `yaml:"layers,omitempty"`
	}{
		Tree:       treeYAML{m.Tree.Name, m.Tree.Version, m.Tree.Namespace, m.Tree.Environment},
		StackOrder: m.StackOrder,
		Layers:     m.Layers,
	}
	if r := m.Requires; r != nil {
		out.Requires = &requiresYAML{r.Norca, r.Deployer}
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(out); err != nil {
		return nil, err
	}
	return buf.Bytes(), enc.Close()
}

// hasComments reports whether a manifest has comments, which a conversion
// does not keep.
func hasComments(data []byte, format config.Format) bool {
	if format == config.FormatHCL {
		tokens, _ := hclsyntax.LexConfig(data, "", hcl.InitialPos)
		return slices.ContainsFunc(tokens, func(t hclsyntax.Token) bool { return t.Type == hclsyntax.TokenComment })
	}
	var node yaml.Node
	if yaml.Unmarshal(data, &node) != nil {
		return false
	}
	var walk func(n *yaml.Node) bool
	walk = func(n *yaml.Node) bool {
		if n.HeadComment != "" || n.LineComment != "" || n.FootComment != "" {
			return true
		}
		return slices.ContainsFunc(n.Content, walk)
	}
	return walk(&node)
}

// encryptedValue is an encrypted value of a tree (!enc:v1:aes-gcm:BASE64).
var encryptedValue = regexp.MustCompile(regexp.QuoteMeta(crypto.EncryptedPrefix) + `[A-Za-z0-9+/]+=*`)

// RekeyResult is what tree rekey changed: the encrypted values per file.
type RekeyResult struct {
	Files map[string]int
	Total int
}

// Rekey encrypts the encrypted values of a tree again with a new key
// (design §9, master key lifecycle): each !enc: value of its text files is
// decrypted with the old vault and encrypted with the new one, in place;
// the rest of each file is kept byte for byte. All or nothing: a value the
// old key does not open stops it before a file is written. With dryRun
// nothing is written.
func Rekey(root string, oldVault, newVault *crypto.Vault, dryRun bool) (*RekeyResult, error) {
	res := &RekeyResult{Files: map[string]int{}}
	rewritten := map[string][]byte{}
	var errs []error
	err := walkTree(root, func(rel, path string) error {
		switch filepath.Ext(rel) {
		case ".hcl", ".yaml", ".yml", ".json":
		default:
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		n := 0
		out := encryptedValue.ReplaceAllFunc(src, func(v []byte) []byte {
			plain, err := oldVault.Decrypt(string(v))
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: an encrypted value the old key does not open: %w", rel, err))
				return v
			}
			again, err := newVault.Encrypt(plain)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", rel, err))
				return v
			}
			n++
			return []byte(again)
		})
		if n > 0 {
			res.Files[rel], res.Total = n, res.Total+n
			rewritten[path] = out
		}
		return nil
	})
	if err == nil {
		err = errors.Join(errs...)
	}
	if err != nil || dryRun {
		return res, err
	}
	for path, out := range rewritten {
		info, err := os.Stat(path)
		if err != nil {
			return res, err
		}
		if err := os.WriteFile(path, out, info.Mode().Perm()); err != nil {
			return res, err
		}
	}
	return res, nil
}
