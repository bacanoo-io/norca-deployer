// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package backupstore

import (
	"errors"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

var (
	errNoAddress = errors.New("is no address: it must be <host>[:<port>], or a URL with http or https")
	errAmazon    = errors.New("must not have the bucket or another name before it: write https://s3.<region>.amazonaws.com")

	outpostsHostRe = regexp.MustCompile(`^.+\.s3-outposts\.[a-z0-9-]+\.amazonaws\.com$`)
)

// ParseEndpoint reads the address of a store as the agents do. "" is Amazon S3, and an address
// without a scheme has https. With one wrong address the agents make no backup at all, also not to
// the other destinations, so this refuses what they refuse. An error continues a text that names
// the endpoint, and has nothing of it.
func ParseEndpoint(endpoint string) (*url.URL, error) {
	if endpoint == "" {
		endpoint = "s3.amazonaws.com"
	}
	if strings.Contains(endpoint, "@") {
		return nil, errors.New("must not have a login: it is for auth")
	}
	whole := strings.Contains(endpoint, "://")
	if !whole {
		endpoint = "https://" + strings.TrimSuffix(endpoint, "/")
	}
	u, err := url.Parse(endpoint)
	switch {
	case err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == "":
		return nil, errNoAddress
	case !whole && strings.Trim(u.Path, "/") != "": // the agents drop that of a URL
		return nil, errors.New("must have no path")
	}
	host := u.Hostname()
	if strings.ContainsFunc(host, func(r rune) bool { return r > unicode.MaxASCII }) {
		return nil, errors.New("must have a name with letters of other languages in its form for DNS, which begins with xn--")
	}
	if net.ParseIP(host) == nil && !isHostName(host) {
		return nil, errNoAddress
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, errors.New("has no port from 1 to 65535")
		}
	}
	switch {
	case strings.Contains(host, ".s3.amazonaws.com"):
		return nil, errAmazon
	case strings.Contains(host, ".googleapis.com") && host != "storage.googleapis.com":
		return nil, errors.New("must be https://storage.googleapis.com for Google Cloud Storage")
	case strings.Contains(host, "s3-outposts") && !outpostsHostRe.MatchString(host):
		return nil, errors.New("must be <name>.s3-outposts.<region>.amazonaws.com for S3 on Outposts")
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

// isHostName is the rule of the S3 client of the agents, which takes more than DNS does.
func isHostName(host string) bool {
	return host != "" && len(host) <= 255 && !strings.ContainsAny(host[:1], "-_.") && !strings.ContainsAny(host[len(host)-1:], "-_") &&
		!strings.ContainsAny(host, "`~!@#$%^&*()+={}[]|\\\"';:><?/ ")
}
