// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package netpath

import (
	"strings"
	"testing"
)

// A proxy password is redacted also when the URL does not parse, or parses
// with the password in its path.
func TestRedact(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		"http://bob:s3cret@proxy:3128":    "http://bob:xxxxx@proxy:3128",
		"http://bob:s3cr%t@proxy:3128":    "http://bob:xxxxx@proxy:3128",
		"http://bob:pa#ss@proxy:3128":     "http://bob:xxxxx@proxy:3128",
		"http://bob:pa/ss@proxy:3128":     "http://bob:xxxxx@proxy:3128",
		"socks5://bob:p@ss@proxy:1080":    "socks5://bob:xxxxx@proxy:1080",
		"bob:s3cret@proxy:3128":           "bob:xxxxx@proxy:3128",
		"http://bob@proxy:3128":           "http://bob@proxy:3128",
		"http://proxy:3128":               "http://proxy:3128",
		"https://10.0.0.11:4646/v1/agent": "https://10.0.0.11:4646/v1/agent",
	} {
		got := Redact(in)
		if got != want || strings.Contains(got, "s3c") || strings.Contains(got, "ss@") && strings.Contains(in, "pa") {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}
