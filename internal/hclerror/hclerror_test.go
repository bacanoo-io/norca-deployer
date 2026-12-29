// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package hclerror

import (
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

func TestFirst(t *testing.T) {
	for src, want := range map[string]string{
		"a = 1 2\n":                     "f:1,7-8: Missing newline after argument; An argument definition must end with a newline.",
		"a = \"%{hunter2}\"\n":          "f:1,8-15: Invalid template control keyword",
		"a = \"%{hunter2}\"\nb = 1 2\n": "f:1,8-15: Invalid template control keyword",
		// The library has the error of the sign first.
		"a = 1 2\nb = 'x'\n": "f:1,7-8: Missing newline after argument; An argument definition must end with a newline.",
	} {
		_, diags := hclsyntax.ParseConfig([]byte(src), "f", hcl.InitialPos)
		if !diags.HasErrors() {
			t.Fatalf("%q: no error", src)
		}
		if got := First(diags); got.Error() != want || got.Place().Filename != "f" {
			t.Errorf("%q: the error is\n%v, want\n%s", src, got, want)
		}
	}
}
