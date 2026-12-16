// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca-deployer/internal/values"
)

// The Consul KV entries of a tree in the implicit module of workbook-cluster:
// a <name>.kv.hcl file per key with a kv_entry "<key>" block, the resource
// kind of Rigger (rigger-design.md 4.5). A resource of Rigger is named by
// its file, whose name allows no slash or dot, so the name is made of the
// key and a hash of it.

// kvVarPrefix starts the names of the plain variables that carry the
// decrypted values of KV entries.
const kvVarPrefix = "kv_value_"

// kvNameUnsafe are the characters of a key a resource name can't hold.
var kvNameUnsafe = regexp.MustCompile(`[^a-z0-9]+`)

// maxRevisionContent is the bound of the compressed, encoded content of a
// release revision (Norca structs.MaxReleaseRevisionContentSize, less the
// variables schemas of the release). The servers check it only when they
// apply, never in a plan.
const maxRevisionContent = 256*1024 - 32*1024

// kvResourceName is the resource name of a key: kv-<the key in lower case
// letters, digits and dashes, cut>-<8 hex digits of its hash>, at most 63
// characters, so two keys never share a name.
func kvResourceName(key string) string {
	sum := sha256.Sum256([]byte(key))
	hash := hex.EncodeToString(sum[:4])

	stem := strings.Trim(kvNameUnsafe.ReplaceAllString(strings.ToLower(key), "-"), "-")
	if limit := 63 - len("kv-") - len("-") - len(hash); len(stem) > limit {
		stem = strings.TrimRight(stem[:limit], "-")
	}

	if stem == "" {
		return "kv-" + hash
	}

	return "kv-" + stem + "-" + hash
}

// kvEntries writes the KV entries into the implicit module below
// moduleDir. An encrypted value is decrypted here and handed to the module
// as a plain variable, so that it is in no file of the stack.
func (s *Stack) kvEntries(moduleDir string, kv *KV, r *values.Resolver, byName map[string]string) error {
	var (
		errs  []error
		saved [][]byte
	)

	for _, e := range kv.Entries {
		target := moduleDir + "/" + kvResourceName(e.Key) + ".kv.hcl"
		if other, ok := byName[target]; ok {
			errs = append(errs, fmt.Errorf("%s and %s are both the file %s of the stack %s", other, e.Source, target, s.Name))

			continue
		}

		byName[target] = e.Source

		f := hclwrite.NewEmptyFile()
		body := f.Body().AppendNewBlock("kv_entry", []string{e.Key}).Body()
		body.SetAttributeValue("namespace", cty.StringVal(kv.Namespace))
		body.SetAttributeValue("path", cty.StringVal(kv.Path))
		body.SetAttributeValue("backend", cty.StringVal(kv.Backend))

		switch {
		case e.Encrypted:
			plain, err := r.Resolve(strings.TrimSpace(string(e.Value)))
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", e.Source, err))

				continue
			}

			body.SetAttributeTraversal("value", hcl.Traversal{hcl.TraverseRoot{Name: "var"}, hcl.TraverseAttr{Name: s.plainVar(plain)}})
			saved = append(saved, []byte(plain))
		// A text HCL keeps as it is: cty normalizes a string to NFC, which
		// would store a decomposed text with other bytes.
		case utf8.Valid(e.Value) && cty.StringVal(string(e.Value)).AsString() == string(e.Value):
			body.SetAttributeValue("value", cty.StringVal(string(e.Value)))
		default:
			body.SetAttributeValue("value_base64", cty.StringVal(base64.StdEncoding.EncodeToString(e.Value)))
		}

		if !e.Encrypted {
			saved = append(saved, e.Value)
		}

		if e.Flags != 0 {
			body.SetAttributeValue("flags", cty.NumberUIntVal(e.Flags))
		}

		if e.CreateOnly {
			body.SetAttributeValue("create_only", cty.True)
		}

		s.Files[target] = hclwrite.Format(f.Bytes())
	}

	// The release stores the values as they are: compressed as the servers
	// compress a revision, they are its least size.
	if size := revisionContentFloor(saved); size > maxRevisionContent {
		errs = append(errs, fmt.Errorf("the Consul KV values of the stack %s are %d bytes compressed, and the content of its release can be at most %d: the servers would refuse it when they apply it; keep large values elsewhere",
			s.Name, size, maxRevisionContent))
	}

	return errors.Join(errs...)
}

// revisionContentFloor is the size the values take in the content of a
// revision at the least: compressed and encoded as Norca encodes a
// revision (gzip at its best compression, base64). The content holds more
// than the values, so it is never larger than the real size.
func revisionContentFloor(values [][]byte) int {
	total := 0
	for _, v := range values {
		total += len(v)
	}

	if base64.StdEncoding.EncodedLen(total) <= maxRevisionContent {
		return base64.StdEncoding.EncodedLen(total)
	}

	var zipped bytes.Buffer

	zw, err := gzip.NewWriterLevel(&zipped, gzip.BestCompression)
	if err != nil {
		return 0
	}

	for _, v := range values {
		_, _ = zw.Write(v)
	}

	if zw.Close() != nil {
		return 0
	}

	return base64.StdEncoding.EncodedLen(zipped.Len())
}

// plainVar makes a variable of the stack and of its module for a value
// resolved here that the servers take as a plain value, and returns its
// name. The value is redacted from what the deployer shows.
func (s *Stack) plainVar(v string) string {
	name := fmt.Sprintf("%s%d", kvVarPrefix, len(s.plainVars)+1)
	s.plainVars = append(s.plainVars, name)
	s.Values[name] = v
	s.Sensitive = append(s.Sensitive, v)

	return name
}

// plainVariablesHCL declares the plain variables names as strings; after
// is true when it follows other declarations in the same file.
func plainVariablesHCL(names []string, after bool) []byte {
	if len(names) == 0 {
		return nil
	}

	f := hclwrite.NewEmptyFile()

	for i, name := range names {
		if i > 0 || after {
			f.Body().AppendNewline()
		}

		b := f.Body().AppendNewBlock("variable", []string{name}).Body()
		b.SetAttributeTraversal("type", hcl.Traversal{hcl.TraverseRoot{Name: "string"}})
	}

	return hclwrite.Format(f.Bytes())
}
