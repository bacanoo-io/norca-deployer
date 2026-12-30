// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package backupstore

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The examples of "Signature Calculations for the Authorization Header" in the API reference of
// Amazon S3.
func TestSign(t *testing.T) {
	login := Login{AccessKey: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}
	// The date is the one of UTC, wherever the program runs.
	now := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC).In(time.FixedZone("", -3600))
	for _, tc := range []struct {
		name, url string
		header    map[string]string
		signed    string
		signature string
	}{
		{"get an object", "https://examplebucket.s3.amazonaws.com/test.txt", map[string]string{"Range": "bytes=0-9"},
			"host;range;x-amz-content-sha256;x-amz-date", "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"},
		{"a query without a value", "https://examplebucket.s3.amazonaws.com/?lifecycle=", nil,
			"host;x-amz-content-sha256;x-amz-date", "fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543"},
		{"list the objects", "https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J", nil,
			"host;x-amz-content-sha256;x-amz-date", "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range tc.header {
				req.Header.Set(k, v)
			}
			sign(req, login, "us-east-1", now)
			want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=" + tc.signed + ", Signature=" + tc.signature
			if got := req.Header.Get("Authorization"); got != want {
				t.Errorf("got  %s\nwant %s", got, want)
			}
		})
	}
}

// The token of a login for a time is signed with the request.
func TestSign_SessionToken(t *testing.T) {
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://h/b/", nil)
	if err != nil {
		t.Fatal(err)
	}
	sign(req, Login{AccessKey: "a", SecretKey: "s", SessionToken: "token"}, "us-east-1", time.Now())
	if req.Header.Get("X-Amz-Security-Token") != "token" ||
		!strings.Contains(req.Header.Get("Authorization"), "SignedHeaders=host;x-amz-content-sha256;x-amz-date;x-amz-security-token,") {
		t.Errorf("got %v", req.Header)
	}
}

func TestEncodeQuery(t *testing.T) {
	got := encodeQuery(url.Values{"prefix": {"a b/ü+~*"}, "list-type": {"2"}})
	if want := "list-type=2&prefix=a%20b%2F%C3%BC%2B~%2A"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
