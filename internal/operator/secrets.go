// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// SecretReader reads the items of a secret of a namespace. The operator
// reads the secrets a Binding names at every run and keeps none of them, so a
// rotated or revoked secret counts from the next run on (design 5.2).
type SecretReader interface {
	ReadSecret(ctx context.Context, namespace, path string) (map[string]string, error)
}

// The secrets a Binding may name are below secretRoot of its own namespace:
// in the directory of the Binding (gitops/<name>/) or in sharedSecrets
// (gitops/shared/), design 5.2.
const (
	secretRoot    = "gitops"
	sharedSecrets = "shared"
)

// AllowedURLsItem is the item of a repository or notification secret that
// names where its credential may be sent: URL prefixes, one per line
// (design 6b, point 6). A secret without it is not used.
const AllowedURLsItem = "allowed_urls"

// refPattern is the form of a secret reference; the schema of the kind
// (kind/binding.schema.json) has the same pattern.
const refPattern = `^gitops/[A-Za-z0-9._-]+/[A-Za-z0-9._/-]+$`

var refRe = regexp.MustCompile(refPattern)

// CheckSecretRef refuses a secret reference of the Binding named binding
// that is not below its own gitops/<binding>/ or below gitops/shared/: an
// absolute path, a "." or ".." segment, an empty segment, or any other
// directory. The path is read in the namespace of the Binding, so another
// namespace can't be named at all. The error names the path, which is no
// secret value.
func CheckSecretRef(binding, path string) error {
	refused := fmt.Errorf("secret %q: a Binding names secrets below %s/%s/ or %s/%s/ of its namespace",
		path, secretRoot, binding, secretRoot, sharedSecrets)

	if !refRe.MatchString(path) {
		return refused
	}

	for segment := range strings.SplitSeq(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return refused
		}
	}

	owner, _, _ := strings.Cut(strings.TrimPrefix(path, secretRoot+"/"), "/")
	if binding == "" || (owner != binding && owner != sharedSecrets) {
		return refused
	}

	return nil
}

// AllowedURL reports whether the credential of a secret with items may be
// sent to rawURL: one line of its allowed_urls item must be a prefix of it.
// A prefix matches with the same scheme and host (port included; both
// compared without case), the same user info (a URL with user info matches
// only a prefix with that same user info), and a path that equals the
// prefix's or lies below it at a segment boundary: https://git.example.com
// takes https://git.example.com/acme but not https://git.example.com.evil.io,
// and https://git.example.com/acme not https://git.example.com/acme-evil. A
// URL whose path has a "." or ".." segment, or that is not absolute, matches
// nothing.
//
// The error names rawURL without its user info, query and fragment, and never
// a value of the secret, the prefixes included. A URL that is a secret itself
// (the url item of a notification secret, whose path can hold a chat token)
// is named too: such a caller does not pass the error on as it is.
func AllowedURL(items map[string]string, rawURL string) error {
	var prefixes []*url.URL

	for line := range strings.Lines(items[AllowedURLsItem]) {
		if p, ok := parseCredentialURL(strings.TrimSpace(line)); ok && p.RawQuery == "" && p.Fragment == "" {
			prefixes = append(prefixes, p)
		}
	}

	if len(prefixes) == 0 {
		return errors.New("the secret has no " + AllowedURLsItem + " item with an absolute URL prefix (one per line): it is not used")
	}

	target, ok := parseCredentialURL(rawURL)
	if !ok {
		return fmt.Errorf("url %s is no absolute URL without . and .. segments: the secret's credential is not sent to it",
			redactURL(rawURL))
	}

	for _, p := range prefixes {
		if hasPrefix(target, p) {
			return nil
		}
	}

	return fmt.Errorf("url %s is not below a prefix of the secret's %s: its credential is not sent there",
		redactURL(rawURL), AllowedURLsItem)
}

// parseCredentialURL parses an absolute URL that a credential may be sent
// to, or a prefix of such URLs: a scheme, an ASCII host (only file: URLs have
// none), no opaque part, and no "." or ".." segment in the decoded path.
func parseCredentialURL(raw string) (*url.URL, bool) {
	if raw == "" {
		return nil, false
	}

	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Opaque != "" || !isASCII(u.Host) {
		return nil, false
	}

	if u.Host == "" && !strings.EqualFold(u.Scheme, "file") {
		return nil, false
	}

	for segment := range strings.SplitSeq(u.Path, "/") {
		if segment == "." || segment == ".." {
			return nil, false
		}
	}

	return u, true
}

// hasPrefix reports whether the URL u lies below the prefix p.
func hasPrefix(u, p *url.URL) bool {
	if !strings.EqualFold(u.Scheme, p.Scheme) || !strings.EqualFold(u.Host, p.Host) {
		return false
	}

	switch {
	case p.User == nil && u.User != nil,
		p.User != nil && (u.User == nil || u.User.String() != p.User.String()):
		return false
	}

	path, prefix := u.Path, p.Path
	if path == "" {
		path = "/"
	}

	if prefix == "" {
		prefix = "/"
	}

	if strings.HasSuffix(prefix, "/") {
		return strings.HasPrefix(path, prefix)
	}

	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

// isASCII reports whether s has only ASCII bytes: a host with other runes
// could fold onto an allowed one (the Kelvin sign onto k) and is refused;
// such a host is written in its punycode form.
func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}

	return true
}

// redactURL is a URL for an error: without user info, query and fragment,
// which can hold credentials. A URL that can't be parsed is not shown.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(unparsable)"
	}

	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""

	return u.String()
}
