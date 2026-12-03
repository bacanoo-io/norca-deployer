// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
)

// The import of the keys of the built-in Consul KV (design §7.12), only
// when asked for: an application may keep run-time state in its keys, and
// an imported key becomes the workbook's. The servers read the key space
// (GET /v1/consul-kv); each key becomes a file below kv/, or an entry block
// of kv/_kv.hcl when its key can't be a path of a checkout.

// apiKVList is the answer of GET /v1/consul-kv.
type apiKVList struct {
	Namespace, Path, Backend string
	Entries                  []struct {
		Key   string
		Value []byte
		Flags uint64
	}
}

// kvEntries imports the key space KVNamespace/KVPath.
func (im *Importer) kvEntries(ctx context.Context, out *Imported, owned map[string]bool) error {
	namespace := im.KVNamespace
	if namespace == "" {
		namespace = kvDefaultNamespace
	}

	kvPath := strings.Trim(im.KVPath, "/")
	if kvPath == "" {
		kvPath = kvDefaultPath
	}

	backend := im.KVBackend
	if backend == "" {
		backend = kvBackendAuto
	}

	var list apiKVList
	if err := getJSON(ctx, im.Client, "/v1/consul-kv?"+im.query("namespace", namespace, "path", kvPath, "backend", backend), &list); err != nil {
		return err
	}

	var (
		files    = map[string][]byte{}
		entries  []kvImported
		prefixes = map[string]bool{}
		secrets  []string
	)

	for _, e := range list.Entries {
		where := fmt.Sprintf("kv-entry %s/%s/%s", namespace, kvPath, e.Key)

		switch {
		case owned[KindKVEntry+"/"+namespace+"/"+kvPath+"/"+e.Key]:
			out.skip("%s: a release owns it", where)

			continue
		case strings.HasPrefix(e.Key, "/") || !kvKey.MatchString(e.Key) || slices.Contains(strings.Split(e.Key, "/"), ".."):
			out.skip("%s: the key has characters a workbook key can't have (letters, digits and . _ / -)", where)

			continue
		}

		if kvSecretName.MatchString(path.Base(e.Key)) {
			secrets = append(secrets, e.Key)
		}

		prefixes[kvImportPrefix(e.Key)] = true

		asEntry := kvEntryText(e.Value)
		asFile := kvFileKey(e.Key) && len(kvDir)+1+len(e.Key) <= pathMaxLength

		switch {
		case asFile && (e.Flags == 0 || !asEntry):
			// One newline more: the load trims one, and editors add one.
			files[kvDir+"/"+e.Key] = append(append([]byte{}, e.Value...), '\n')

			if e.Flags != 0 {
				out.Warnings = append(out.Warnings, fmt.Sprintf("the key %s has flags %d, which a file of kv/ does not keep, "+
					"and a value an entry block can't hold: set them by hand", e.Key, e.Flags))
			}
		case asEntry:
			entries = append(entries, kvImported{key: e.Key, value: string(e.Value), flags: e.Flags})
		default:
			out.skip("%s: the key can't be a file of the workbook and its value is no text an entry block holds: write it by hand", where)

			continue
		}
	}

	if len(files) == 0 && len(entries) == 0 {
		return nil
	}

	for p, data := range files {
		out.Files[p] = data
	}

	out.Files[kvControl] = kvControlHCL(namespace, kvPath, backend, slices.Sorted(maps.Keys(prefixes)), entries)

	if len(secrets) > 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("the keys %s look like secrets and are written in plain text: "+
			"write their values as encrypted values before you commit the workbook", strings.Join(secrets, ", ")))
	}

	return nil
}

// kvImported is a key written as an entry block.
type kvImported struct {
	key, value string
	flags      uint64
}

// kvFileKey reports whether a key can be a path below kv/: every segment a
// file or directory name of a checkout, none that the tree leaves out (_
// and . names), and no empty segment (a key that ends with /).
func kvFileKey(key string) bool {
	for _, seg := range strings.Split(key, "/") {
		if seg == "" || ignored(seg) || badName(seg) != "" {
			return false
		}
	}

	return true
}

// kvImportPrefix is the prefix an import declares for a key: its first
// segment, with the slash.
func kvImportPrefix(key string) string {
	if first, _, ok := strings.Cut(key, "/"); ok {
		return first + "/"
	}

	return key
}

// kvControlHCL writes kv/_kv.hcl: the key space (the backend when it is
// not auto), a sync prefix per first segment, and the entries of the keys that can't be files.
func kvControlHCL(namespace, kvPath, backend string, prefixes []string, entries []kvImported) []byte {
	f := hclwrite.NewEmptyFile()
	body := f.Body()
	body.SetAttributeValue("namespace", cty.StringVal(namespace))
	body.SetAttributeValue("path", cty.StringVal(kvPath))

	if backend != kvBackendAuto {
		body.SetAttributeValue("backend", cty.StringVal(backend))
	}

	for _, p := range prefixes {
		body.AppendNewline()
		body.AppendNewBlock("prefix", []string{p}).Body().SetAttributeValue("mode", cty.StringVal(kvModeSync))
	}

	slices.SortFunc(entries, func(a, b kvImported) int { return strings.Compare(a.key, b.key) })

	for _, e := range entries {
		body.AppendNewline()

		b := body.AppendNewBlock("entry", []string{e.key}).Body()
		b.SetAttributeValue("value", cty.StringVal(e.value))

		if e.flags != 0 {
			b.SetAttributeValue("flags", cty.NumberUIntVal(e.flags))
		}
	}

	return hclwrite.Format(f.Bytes())
}

// kvEntryText reports whether a value can be the value of an entry block
// as it is: text without control characters but newlines and tabs, and
// without the template sequences ${ and %{, which kv/_kv.hcl (read as HCL
// 1) and the writer (HCL 2) escape differently.
func kvEntryText(value []byte) bool {
	if !utf8.Valid(value) || bytes.Contains(value, []byte("${")) || bytes.Contains(value, []byte("%{")) {
		return false
	}

	for _, r := range string(value) {
		if r < 0x20 && r != '\n' && r != '\t' {
			return false
		}
	}

	return true
}
