// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package fedverify

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/rigger/sign"
)

// The refusal of a package says what its statements name, and nothing a
// signer chose the form of: a lineage is quoted only when it is an id as
// the servers make them, any other value is counted, and so are the
// lineages above the few a message holds.
func TestNamedLineages(t *testing.T) {
	t.Parallel()

	const digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

	statement := func(digest, lineage string) sign.Signature {
		optional := map[string]string{}
		if lineage != "" {
			optional["rigger.lineage"] = lineage
		}

		raw, err := json.Marshal(map[string]any{
			"critical": map[string]any{"image": map[string]string{"docker-manifest-digest": digest}},
			"optional": optional,
		})
		if err != nil {
			t.Fatal(err)
		}

		return sign.Signature{Payload: string(raw)}
	}

	a, b := "11111111-2222-3333-4444-555555555555", "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	long := strings.Repeat("x", 4096)

	var many []sign.Signature
	for i := range 40 {
		many = append(many, statement(digest, fmt.Sprintf("%08d-2222-3333-4444-555555555555", i)))
	}

	for name, tc := range map[string]struct {
		sigs []sign.Signature
		want string
	}{
		"no signature":      {nil, "none of them names a lineage"},
		"no lineage":        {[]sign.Signature{statement(digest, "")}, "none of them names a lineage"},
		"another digest":    {[]sign.Signature{statement("sha256:"+strings.Repeat("2", 64), a)}, "none of them names a lineage"},
		"one lineage":       {[]sign.Signature{statement(digest, a)}, "they name the lineage " + a},
		"two, one repeated": {[]sign.Signature{statement(digest, b), statement(digest, a), statement(digest, a)}, "they name the lineage " + a + ", " + b},
		"values of no id":   {[]sign.Signature{statement(digest, long), statement(digest, "a lineage\nof mine")}, "they name 2 values that are no lineage of a config (not quoted)"},
		"an id and no id":   {[]sign.Signature{statement(digest, long), statement(digest, a)}, "they name the lineage " + a + " and 1 value that is no lineage of a config (not quoted)"},
		"more than it holds": {
			many,
			"they name the lineage 00000000-2222-3333-4444-555555555555, 00000001-2222-3333-4444-555555555555, " +
				"00000002-2222-3333-4444-555555555555 and 37 more",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if got := namedLineages(digest, tc.sigs); got != tc.want {
				t.Errorf("namedLineages = %.300q, want %q", got, tc.want)
			}
		})
	}
}
