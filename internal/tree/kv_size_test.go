// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// The KV values of workbook-cluster are stored as they are in the content
// of its release revision, which the servers bound (compressed and
// encoded) only when they apply it, never in a plan. Values that already
// exceed the bound compressed are refused offline (doc/errors.md 4.7);
// values that compress well pass.
func TestBuild_KVReleaseContentSize(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(1, 2))
	files := map[string]string{"kv/_kv.hcl": "namespace = \"apps\"\nbackend = \"bus\"\n\nprefix \"app/\" {}\n"}
	for i := range 3 {
		b := make([]byte, 64*1024)
		for j := range b {
			b[j] = byte(rng.Uint32())
		}
		// Hex: valid UTF-8, half as dense as random bytes.
		files[fmt.Sprintf("kv/app/blob%d", i)] = hex.EncodeToString(b)
	}

	tr, err := Load(kvTree(files))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Build(tr, "eu-1", nil, testResolver()); err == nil || !strings.Contains(err.Error(), "compressed") {
		t.Fatalf("err = %v", err)
	}

	for i := range 3 {
		files[fmt.Sprintf("kv/app/blob%d", i)] = strings.Repeat("a", 128*1024)
	}
	if tr, err = Load(kvTree(files)); err != nil {
		t.Fatal(err)
	}
	if _, err := Build(tr, "eu-1", nil, testResolver()); err != nil {
		t.Fatalf("compressible values: %v", err)
	}
}
