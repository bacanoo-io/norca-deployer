// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The Consul KV entries of a tree (design §7.12): the files below kv/ are
// keys of the built-in Consul KV of Norca, their contents the values, and
// kv/_kv.hcl names the key space and the prefixes the workbook manages.
// The keys are resources of the stack workbook-cluster (kind kv-entry).

// KindKVEntry is a key of the built-in Consul KV.
const KindKVEntry = "kv-entry"

const (
	// kvDir is the directory of the keys, at the root of a tree.
	kvDir = "kv"
	// kvControl is the file of the key space and the prefixes; walk
	// leaves it out as it starts with _, so it is read by its name.
	kvControl = "kv/_kv.hcl"

	// The defaults of the key space: those of the kv block of the
	// clients' consul_compat.
	kvDefaultNamespace = "default"
	kvDefaultPath      = "consul/kv"

	// The backends of the built-in KV; auto is resolved by the servers as
	// the clients resolve it (bus when the servers run a system bus).
	kvBackendAuto      = "auto"
	kvBackendBus       = "bus"
	kvBackendVariables = "variables"

	// The modes of a prefix.
	kvModeSync       = "sync"
	kvModeCreateOnly = "create-only"

	// The largest value of a key: 512 KiB on bus (as Consul), 64 KiB on
	// variables, where the store answers a 500 above it.
	kvMaxValueBus       = 512 * 1024
	kvMaxValueVariables = 64 * 1024
)

// kvKey is the rule of a key (design §7.12).
var kvKey = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

// kvPathRule is the rule of the path of a key space: that of the path of
// the kv block of the clients' consul_compat, which the servers apply to
// a kv-entry too (Norca structs.releaseKVPath): no dot, ~ allowed, at most
// 64 characters.
var kvPathRule = regexp.MustCompile(`^[a-zA-Z0-9-_~/]{1,64}$`)

// kvSecretName is the part of a key's last segment that looks like a
// secret; such a key in plain text is warned about (design §9).
var kvSecretName = regexp.MustCompile(`(?i)password|secret|token`)

// KVConfig is kv/_kv.hcl.
type KVConfig struct {
	Namespace           string     `yaml:"namespace"`
	Path                string     `yaml:"path"`
	Backend             string     `yaml:"backend"`
	TrimTrailingNewline *bool      `yaml:"trim_trailing_newline"`
	Prefixes            []KVPrefix `yaml:"prefix"`
	Entries             []KVInline `yaml:"entry"`
}

// KVPrefix is a prefix "<prefix>" block: the keys below it and their mode.
type KVPrefix struct {
	Name string `yaml:"name"`
	Mode string `yaml:"mode"`
}

// LabelledBlock makes prefix "app/" { ... } a prefix named app/.
func (KVPrefix) LabelledBlock() {}

// KVInline is an entry "<key>" block: a small value written in _kv.hcl.
type KVInline struct {
	Name  string `yaml:"name"`
	Value string `yaml:"value"`
	Flags uint64 `yaml:"flags"`
}

// LabelledBlock makes entry "feature/x" { ... } the entry of feature/x.
func (KVInline) LabelledBlock() {}

// KV is the key space of a tree and its keys, checked.
type KV struct {
	Namespace string
	Path      string
	Backend   string
	Entries   []KVEntry
}

// KVEntry is a key of the tree.
type KVEntry struct {
	Key   string
	Value []byte
	Flags uint64
	// CreateOnly keys are created when missing and never written again.
	CreateOnly bool
	// Encrypted values are an !enc: token, decrypted when the stack is
	// built and sent as a sensitive value.
	Encrypted bool
	// Source is the file or the entry block the key comes from.
	Source string
}

// addKV keeps a file below kv/ for loadKV.
func (t *Tree) addKV(fsys fs.FS, p string) error {
	data, err := fs.ReadFile(fsys, p)
	if err != nil {
		return err
	}

	if t.kvFiles == nil {
		t.kvFiles = map[string][]byte{}
	}

	t.kvFiles[strings.TrimPrefix(p, kvDir+"/")] = data

	return nil
}

// loadKV reads kv/_kv.hcl and checks the keys of the tree against it. A
// tree without kv/ has no KV.
func (t *Tree) loadKV(fsys fs.FS) error {
	control, err := fs.ReadFile(fsys, kvControl)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		if len(t.kvFiles) > 0 {
			return fmt.Errorf("%s: the keys of kv/ need %s, which names their key space and prefixes", kvDir+"/", kvControl)
		}

		return nil
	case err != nil:
		return err
	}

	cfg := &KVConfig{}
	if err := config.DecodeInto(control, config.FormatHCL, cfg); err != nil {
		return fmt.Errorf("%s: %w", kvControl, err)
	}

	kv, warnings, err := cfg.check(t.kvFiles)
	if err != nil {
		return err
	}

	t.KV = kv
	t.Warnings = append(t.Warnings, warnings...)

	return nil
}

// check checks the key space, the prefixes and the keys, and returns them
// with what is odd but allowed.
func (c *KVConfig) check(files map[string][]byte) (*KV, []string, error) {
	var errs []error

	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	kv := &KV{Namespace: c.Namespace, Path: strings.Trim(c.Path, "/"), Backend: c.Backend}
	if kv.Namespace == "" {
		kv.Namespace = kvDefaultNamespace
	}

	if kv.Path == "" {
		kv.Path = kvDefaultPath
	}

	if kv.Backend == "" {
		kv.Backend = kvBackendAuto
	}

	if !kvPathRule.MatchString(kv.Path) {
		fail("%s: path %q: the path of the kv block of consul_compat: letters, digits and - _ ~ /, at most 64", kvControl, c.Path)
	}

	switch kv.Backend {
	case kvBackendAuto, kvBackendBus, kvBackendVariables:
	default:
		fail("%s: backend %q: auto, bus or variables (only the built-in Consul KV of Norca is managed)", kvControl, kv.Backend)
	}

	modes := map[string]string{}

	for _, p := range c.Prefixes {
		mode := p.Mode
		if mode == "" {
			mode = kvModeSync
		}

		switch {
		case p.Name == "" || strings.HasPrefix(p.Name, "/") || !kvKey.MatchString(p.Name):
			fail("%s: prefix %q: letters, digits and . _ / -, no leading /", kvControl, p.Name)
		case mode != kvModeSync && mode != kvModeCreateOnly:
			fail("%s: prefix %q: mode %q: sync or create-only", kvControl, p.Name, p.Mode)
		case modes[p.Name] != "":
			fail("%s: prefix %q is declared twice", kvControl, p.Name)
		}

		modes[p.Name] = mode
	}

	trim := c.TrimTrailingNewline == nil || *c.TrimTrailingNewline

	type source struct {
		value  []byte
		flags  uint64
		source string
	}

	keys := map[string]source{}

	for key, data := range files {
		if trim {
			data = trimNewline(data)
		}

		keys[key] = source{value: data, source: kvDir + "/" + key}
	}

	for _, e := range c.Entries {
		if other, ok := keys[e.Name]; ok {
			fail("%s: entry %q is also %s", kvControl, e.Name, other.source)

			continue
		}

		keys[e.Name] = source{value: []byte(e.Value), flags: e.Flags, source: fmt.Sprintf("%s: entry %q", kvControl, e.Name)}
	}

	var warnings []string

	for _, key := range slices.Sorted(maps.Keys(keys)) {
		s := keys[key]

		mode, err := kvMode(key, modes)
		if err != nil {
			fail("%s: %w", s.source, err)

			continue
		}

		if err := kv.checkValue(key, s.value, s.flags); err != nil {
			fail("%s: %w", s.source, err)

			continue
		}

		encrypted := bytes.HasPrefix(bytes.TrimSpace(s.value), []byte(crypto.EncryptedPrefix))
		if !encrypted && kvSecretName.MatchString(path.Base(key)) {
			warnings = append(warnings, fmt.Sprintf("%s: the key %s looks like a secret and is in plain text in the workbook; "+
				"keep secrets in secrets/, or write the value as an encrypted value", s.source, key))
		}

		kv.Entries = append(kv.Entries, KVEntry{
			Key: key, Value: s.value, Flags: s.flags, CreateOnly: mode == kvModeCreateOnly, Encrypted: encrypted, Source: s.source,
		})
	}

	return kv, warnings, errors.Join(errs...)
}

// kvMode is the mode of the longest declared prefix of key; a key outside
// every prefix is an error (design §7.12: ownership is always stated).
func kvMode(key string, modes map[string]string) (string, error) {
	switch {
	case strings.HasPrefix(key, "/") || !kvKey.MatchString(key):
		return "", fmt.Errorf("the key %q: letters, digits and . _ / -, no leading /", key)
	case slices.Contains(strings.Split(key, "/"), ".."):
		return "", fmt.Errorf("the key %q has a .. segment", key)
	}

	best := ""

	for p := range modes {
		if strings.HasPrefix(key, p) && len(p) > len(best) {
			best = p
		}
	}

	if best == "" {
		return "", fmt.Errorf("the key %s is under no prefix of %s", key, kvControl)
	}

	return modes[best], nil
}

// checkValue checks a value against the limits of the backend; with auto
// only those of both.
func (kv *KV) checkValue(key string, value []byte, flags uint64) error {
	limit := kvMaxValueBus
	if kv.Backend == kvBackendVariables {
		limit = kvMaxValueVariables
	}

	switch {
	case len(value) > limit:
		return fmt.Errorf("the value of %s has %d bytes, the %s backend takes at most %d", key, len(value), kv.Backend, limit)
	case flags != 0 && kv.Backend == kvBackendBus:
		return fmt.Errorf("the key %s has flags, which the bus backend does not keep", key)
	}

	return nil
}

// trimNewline removes one final newline (LF or CRLF), which editors add.
func trimNewline(data []byte) []byte {
	if out, ok := bytes.CutSuffix(data, []byte("\r\n")); ok {
		return out
	}

	out, _ := bytes.CutSuffix(data, []byte("\n"))

	return out
}
