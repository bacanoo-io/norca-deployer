// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package values

import (
	"testing"
)

// An error about a values file has the place and the reason, and no text of the
// file, which can be a password.
func TestParseVars_ErrorShowsNoText(t *testing.T) {
	for src, want := range map[string]string{
		"a = 1\npassword = \"ab%{hunter2}\"\n": "v.hcl:2,17-24: Invalid template control keyword",
		"a \"hunter2\"\n":                      "v.hcl:1,12-2,1: Invalid block definition; A block definition must have block content delimited by \"{\" and \"}\", starting on the same line as the block header.",
		"a = { x = 1, x = hunter2 }\n":         "v.hcl: a is not a plain value: v.hcl:1,18-25: Variables not allowed; Variables may not be used here.",
		"a = upper(\"hunter2\")\n":             "v.hcl: a is not a plain value: v.hcl:1,5-21: Function calls not allowed; Functions may not be called here.",
		"a = [\"hunter2\"].hunter2\n":          "v.hcl: a is not a plain value: v.hcl:1,16-24: Unsupported attribute",
		"a = 1\nhunter2 {\n}\n":                "v.hcl:2,1-8: a block in a values file, which has only attributes with plain values",
	} {
		if _, err := ParseVars([]byte(src), "v.hcl"); err == nil || err.Error() != want {
			t.Errorf("%q: the error is\n%v, want\n%s", src, err, want)
		}
	}
}
