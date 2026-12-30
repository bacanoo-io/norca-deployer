// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package backupstore

import (
	"strings"
	"testing"
)

// The answers are those of the S3 client of Norca 7.3.0 for each address.
func TestParseEndpoint(t *testing.T) {
	const (
		noAddress = "is no address"
		noPath    = "must have no path"
		port      = "has no port"
		amazon    = "https://s3.<region>.amazonaws.com"
	)
	for _, tc := range []struct{ endpoint, want, err string }{
		{"", "https://s3.amazonaws.com", ""},
		{"s3.example.com", "https://s3.example.com", ""},
		{"s3.example.com/", "https://s3.example.com", ""},
		{"s3.example.com:9000", "https://s3.example.com:9000", ""},
		{"s3.example.com?x=1", "https://s3.example.com", ""},
		{"HTTP://minio_1:9000", "http://minio_1:9000", ""},
		{"https://s3.example.com/minio/", "https://s3.example.com", ""}, // the agents drop it here
		{"[::1]:9000", "https://[::1]:9000", ""},
		{"s3.example.com.", "https://s3.example.com.", ""},
		{"s3.eu-central-1.amazonaws.com", "https://s3.eu-central-1.amazonaws.com", ""},
		{"bucket.vpce-1a2b3c4d-5e6f.s3.us-east-1.vpce.amazonaws.com", "https://bucket.vpce-1a2b3c4d-5e6f.s3.us-east-1.vpce.amazonaws.com", ""},
		{"a.s3-outposts.eu-west-1.amazonaws.com", "https://a.s3-outposts.eu-west-1.amazonaws.com", ""},
		{"storage.googleapis.com", "https://storage.googleapis.com", ""},

		{"s3.example.com/minio", "", noPath},
		{"/s3.example.com", "", noAddress},
		{"//s3.example.com", "", noAddress},
		{"https:/s3.example.com", "", noPath},
		{"https:s3.example.com", "", noAddress},
		{"https://", "", noAddress},
		{"ftp://s3.example.com", "", "http or https"},
		{" s3.example.com", "", noAddress},
		{"s3 .example.com", "", noAddress},
		{"::1", "", noAddress},
		{"https://::1", "", noAddress},
		{"https://-bad.example", "", noAddress},
		{"bad-", "", noAddress},
		{"_bad", "", noAddress},
		{".bad", "", noAddress},
		{"minio!x", "", noAddress},
		{"a${b", "", noAddress},
		{"s3.example.com:abc", "", noAddress},
		{"s3.example.com:99999", "", port},
		{"s3.example.com:0", "", port},
		{"https://bücher.example", "", "xn--"},
		{"https://bucket.s3.amazonaws.com", "", amazon},
		{"x.googleapis.com", "", "https://storage.googleapis.com"},
		{"s3-outposts.example.com", "", ".s3-outposts."},
		{"https://a:FindMe@s3.example.com", "", "must not have a login"},
		{"a:FindMe@s3.example.com/x", "", "must not have a login"},
	} {
		u, err := ParseEndpoint(tc.endpoint)
		if tc.err == "" {
			if err != nil || u.String() != tc.want {
				t.Errorf("%q: got %v, %v", tc.endpoint, u, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.err) || strings.Contains(err.Error(), "FindMe") {
			t.Errorf("%q: got %v, %v, want an error with %q", tc.endpoint, u, err, tc.err)
		}
	}
}
