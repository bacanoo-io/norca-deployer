// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"strings"
	"testing"
)

func TestSecretRef_Boundary(t *testing.T) {
	tests := []struct {
		name    string
		binding string
		path    string
		wantOK  bool
	}{
		{name: "own prefix", binding: "platform", path: "gitops/platform/git", wantOK: true},
		{name: "own prefix deeper", binding: "platform", path: "gitops/platform/tokens/apps", wantOK: true},
		{name: "shared prefix", binding: "platform", path: "gitops/shared/ca", wantOK: true},
		{name: "another binding", binding: "platform", path: "gitops/other/git"},
		{name: "a binding whose name starts with the own one", binding: "platform", path: "gitops/platformx/git"},
		{name: "dot dot after the own prefix", binding: "platform", path: "gitops/platform/../x"},
		{name: "dot dot into another binding", binding: "platform", path: "gitops/shared/../other/git"},
		{name: "dot segment", binding: "platform", path: "gitops/platform/./git"},
		{name: "absolute", binding: "platform", path: "/gitops/platform/x"},
		{name: "outside gitops", binding: "platform", path: "secrets/x"},
		{name: "the prefix alone", binding: "platform", path: "gitops/platform/"},
		{name: "the binding directory", binding: "platform", path: "gitops/platform"},
		{name: "empty segment", binding: "platform", path: "gitops/platform//git"},
		{name: "trailing slash", binding: "platform", path: "gitops/platform/git/"},
		{name: "backslash", binding: "platform", path: `gitops/platform/..\x`},
		{name: "empty", binding: "platform", path: ""},
		{name: "no binding name", binding: "", path: "gitops//git"},
		{name: "binding named dot dot", binding: "..", path: "gitops/../x"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckSecretRef(tt.binding, tt.path)
			if tt.wantOK && err != nil {
				t.Fatalf("CheckSecretRef(%q, %q): %v", tt.binding, tt.path, err)
			}
			if !tt.wantOK && err == nil {
				t.Fatalf("CheckSecretRef(%q, %q) passed, want it refused", tt.binding, tt.path)
			}
		})
	}
}

// secretItems is a repository secret with credentials that no error may name.
func secretItems(allowed string) map[string]string {
	return map[string]string{
		"allowed_urls":    allowed,
		"token":           "tok-9f8e7d6c5b4a",
		"password":        "hunter2-secret",
		"ssh_private_key": "-----BEGIN OPENSSH PRIVATE KEY-----\nAAAA\n-----END OPENSSH PRIVATE KEY-----",
	}
}

// assertNamesNoItem fails when err holds a value of the secret.
func assertNamesNoItem(t *testing.T, err error, items map[string]string) {
	t.Helper()
	for key, v := range items {
		for line := range strings.SplitSeq(v, "\n") {
			if line = strings.TrimSpace(line); line != "" && strings.Contains(err.Error(), line) {
				t.Errorf("the error names the item %s of the secret: %v", key, err)
			}
		}
	}
}

func TestAllowedURLs_PrefixMatch(t *testing.T) {
	items := secretItems("https://git.example.com/acme/\n\n  https://API.example.com  \nssh://git@git.example.com/acme/\n")
	for _, u := range []string{
		"https://git.example.com/acme/platform.git",
		"HTTPS://GIT.example.com/acme/platform.git",
		"https://api.example.com/v1/repos/acme/platform",
		"https://api.example.com",
		"ssh://git@git.example.com/acme/platform.git",
	} {
		if err := AllowedURL(items, u); err != nil {
			t.Errorf("AllowedURL(%q): %v", u, err)
		}
	}
}

func TestAllowedURLs_OtherHostRefused(t *testing.T) {
	items := secretItems("https://git.example.com/acme/")
	const u = "https://evil.example.org/acme/platform.git"

	err := AllowedURL(items, u)
	if err == nil {
		t.Fatalf("AllowedURL(%q) passed, want it refused", u)
	}
	if !strings.Contains(err.Error(), u) {
		t.Errorf("the error does not name the URL: %v", err)
	}
	assertNamesNoItem(t, err, items)
}

func TestAllowedURLs_MissingItem(t *testing.T) {
	for name, items := range map[string]map[string]string{
		"no item":         {"token": "tok-9f8e7d6c5b4a"},
		"empty item":      {"allowed_urls": "", "token": "tok-9f8e7d6c5b4a"},
		"blank lines":     {"allowed_urls": "\n  \n", "token": "tok-9f8e7d6c5b4a"},
		"no usable lines": {"allowed_urls": "git.example.com\n/acme/\n", "token": "tok-9f8e7d6c5b4a"},
	} {
		t.Run(name, func(t *testing.T) {
			err := AllowedURL(items, "https://git.example.com/acme/platform.git")
			if err == nil {
				t.Fatalf("AllowedURL passed, want a secret without allowed_urls refused")
			}
			assertNamesNoItem(t, err, items)
		})
	}
}

func TestAllowedURLs_PathBoundary(t *testing.T) {
	tests := []struct {
		name    string
		allowed string
		url     string
		wantOK  bool
	}{
		{name: "host prefix does not take a longer host", allowed: "https://git.example.com", url: "https://git.example.com.evil.io/"},
		{name: "host prefix does not take a longer host without path", allowed: "https://git.example.com", url: "https://git.example.com.evil.io"},
		{name: "host prefix takes every path", allowed: "https://git.example.com", url: "https://git.example.com/acme/x.git", wantOK: true},
		{name: "path prefix takes itself", allowed: "https://git.example.com/acme", url: "https://git.example.com/acme", wantOK: true},
		{name: "path prefix takes below", allowed: "https://git.example.com/acme", url: "https://git.example.com/acme/x.git", wantOK: true},
		{name: "path prefix does not take a longer segment", allowed: "https://git.example.com/acme", url: "https://git.example.com/acme-evil/x.git"},
		{name: "slash prefix does not take the bare path", allowed: "https://git.example.com/acme/", url: "https://git.example.com/acmex"},
		{name: "dot dot leaves the prefix", allowed: "https://git.example.com/acme/", url: "https://git.example.com/acme/../evil/x.git"},
		{name: "encoded dot dot leaves the prefix", allowed: "https://git.example.com/acme/", url: "https://git.example.com/acme/%2e%2e/evil/x.git"},
		{name: "encoded slash", allowed: "https://git.example.com/acme/", url: "https://git.example.com/acme%2F..%2Fevil/x.git"},
		{name: "other port", allowed: "https://git.example.com/", url: "https://git.example.com:8443/acme/x.git"},
		{name: "other scheme", allowed: "https://git.example.com/", url: "http://git.example.com/acme/x.git"},
		{name: "userinfo naming the allowed host", allowed: "https://git.example.com", url: "https://git.example.com@evil.io/acme/x.git"},
		{name: "userinfo against a prefix without it", allowed: "https://git.example.com/", url: "https://user:pw@git.example.com/acme/x.git"},
		{name: "other user than the prefix", allowed: "ssh://git@git.example.com/", url: "ssh://other@git.example.com/acme/x.git"},
		{name: "same user as the prefix", allowed: "ssh://git@git.example.com/", url: "ssh://git@git.example.com/acme/x.git", wantOK: true},
		{name: "query of the url is no path", allowed: "https://git.example.com/acme/", url: "https://git.example.com/acme/x.git?a=b", wantOK: true},
		{name: "unparsable url", allowed: "https://git.example.com/", url: "https://git.example.com/%zz"},
		{name: "scp form is not a url", allowed: "ssh://git@git.example.com/", url: "git@git.example.com:acme/x.git"},
		{name: "relative url", allowed: "https://git.example.com/", url: "/acme/x.git"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := AllowedURL(map[string]string{"allowed_urls": tt.allowed}, tt.url)
			if tt.wantOK && err != nil {
				t.Fatalf("AllowedURL(%q) with %q: %v", tt.url, tt.allowed, err)
			}
			if !tt.wantOK && err == nil {
				t.Fatalf("AllowedURL(%q) with %q passed, want it refused", tt.url, tt.allowed)
			}
		})
	}
}

func TestAllowedURLs_ErrorNamesNoUserinfo(t *testing.T) {
	err := AllowedURL(secretItems("https://git.example.com/"), "https://user:pw-in-url-123@evil.io/acme/x.git")
	if err == nil {
		t.Fatal("AllowedURL passed, want it refused")
	}
	if strings.Contains(err.Error(), "pw-in-url-123") {
		t.Errorf("the error names the password of the URL: %v", err)
	}
	if !strings.Contains(err.Error(), "evil.io/acme/x.git") {
		t.Errorf("the error does not name the URL: %v", err)
	}
}
