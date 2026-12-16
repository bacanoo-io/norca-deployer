// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"

	"github.com/bacanoo-io/norca-deployer/internal/netpath"
	"github.com/bacanoo-io/norca/rigger/credstore"
	"github.com/bacanoo-io/norca/rigger/fetch"
)

// The Rigger library reads git repositories with go-git v5, whose http
// client is one for the process. The packer installs one that takes the
// route of a binding's git host from the context of a pack: the TLS
// settings of the binding (its CA, insecure_skip_verify) for the binding's
// origin only, and the git path of the startup configuration (the hop to
// the git host) for every request to the binding's host, as the fetch of
// the binding itself goes. It keeps credentials to the origin they are
// for, as the library's own client does.

// sourceRoute is how the sources of a stack on the git host of a binding
// are reached.
type sourceRoute struct {
	// origin is that of the binding's repository (originOf); host is its
	// host name, in lower case.
	origin, host string
	// atOrigin sends the requests to origin: with the TLS of the binding,
	// over the path when there is one. Nil when onHost sends them.
	atOrigin *http.Transport
	// onHost sends the other requests to host over the git path. Nil
	// without a path: they go as net/http sends them.
	onHost *http.Transport
	// hop names the hop of the git path (netpath.Path.Name), "" for a
	// direct path or none: a source on host over ssh, which cannot take
	// the hop, is refused with it.
	hop string
}

// routeFor is the route of the binding's repository (opts) for its sources:
// its TLS for the sources at the same origin, the scheme, the host and the
// port (insecure_skip_verify for :443 does not cover :8443), and its git
// path (opts.Path) for those on the same host, whatever the scheme and the
// port. Nil when it changes nothing.
func routeFor(opts *FetchOptions) *sourceRoute {
	if opts == nil {
		return nil
	}

	origin, ok := sourceOrigin(opts.URL)
	if !ok {
		return nil
	}

	r := &sourceRoute{origin: origin, host: originHost(origin)}

	cfg := originTLS(opts, origin)

	switch {
	case opts.Path != nil:
		// The connection layer says how the host is reached: the proxy
		// variables of the environment are not read, as for the binding.
		r.onHost = netpath.Transport(opts.Path, nil)
		if cfg != nil {
			r.atOrigin = netpath.Transport(opts.Path, cfg)
		}

		if opts.Path.Profile != nil {
			r.hop = opts.Path.Name()
		}
	case cfg != nil:
		t := http.DefaultTransport.(*http.Transport).Clone() //nolint:errcheck,forcetypeassert // the type of net/http
		t.TLSClientConfig = cfg
		r.atOrigin = t
	default:
		return nil
	}

	return r
}

// originTLS is the TLS configuration of the binding's https origin; nil
// when its TLS settings change nothing or the origin is no https one.
func originTLS(opts *FetchOptions, origin string) *tls.Config {
	if opts.TLS == nil || (!opts.TLS.InsecureSkipVerify && opts.TLS.CACertPEM == "") || !strings.HasPrefix(origin, "https://") {
		return nil
	}

	cfg := &tls.Config{InsecureSkipVerify: opts.TLS.InsecureSkipVerify, MinVersion: tls.VersionTLS12} //nolint:gosec // G402: insecure_skip_verify is the user's explicit choice
	if opts.TLS.CACertPEM != "" {
		pool, _ := x509.SystemCertPool()
		if pool == nil {
			pool = x509.NewCertPool()
		}

		pool.AppendCertsFromPEM([]byte(opts.TLS.CACertPEM))
		cfg.RootCAs = pool
	}

	return cfg
}

// originHost is the host name of an origin of sourceOrigin
// (scheme://host:port).
func originHost(origin string) string {
	_, hostPort, _ := strings.Cut(origin, "://")
	if i := strings.LastIndex(hostPort, ":"); i >= 0 {
		return hostPort[:i]
	}

	return hostPort
}

// transportFor is the transport of a request to u; nil sends it as net/http
// does.
func (r *sourceRoute) transportFor(u *url.URL) *http.Transport {
	if r.atOrigin != nil && originOf(u) == r.origin {
		return r.atOrigin
	}

	if r.onHost != nil && strings.EqualFold(u.Hostname(), r.host) {
		return r.onHost
	}

	return nil
}

// refuseSSH is why a source over ssh at repository is not fetched: it is on
// the host of the binding, which the git path reaches over a hop, and the
// library dials ssh without it. Nil for another source.
func (r *sourceRoute) refuseSSH(repository string) error {
	if r == nil || r.hop == "" || !fetch.SSHRepository(repository) {
		return nil
	}

	origin, ok := sourceOrigin(repository)
	if !ok || originHost(origin) != r.host {
		return nil
	}

	return fmt.Errorf("the git path of the startup configuration reaches %s over the %s, and a source over ssh does not take it: "+
		"write the source as an https URL of the same repository", r.host, r.hop)
}

// close closes the idle connections of the route.
func (r *sourceRoute) close() {
	if r == nil {
		return
	}

	for _, t := range []*http.Transport{r.atOrigin, r.onHost} {
		if t != nil {
			t.CloseIdleConnections()
		}
	}
}

type sourceRouteKey struct{}

// withSourceRoute is ctx with the route of a binding's git host; nil
// changes nothing.
func withSourceRoute(ctx context.Context, r *sourceRoute) context.Context {
	if r == nil {
		return ctx
	}

	return context.WithValue(ctx, sourceRouteKey{}, r)
}

// sourceTransport sends a request on the binding's git host by its route
// (sourceRoute), and any other as net/http does.
type sourceTransport struct{}

func (sourceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if r, ok := req.Context().Value(sourceRouteKey{}).(*sourceRoute); ok {
		if t := r.transportFor(req.URL); t != nil {
			return t.RoundTrip(req)
		}
	}

	return http.DefaultTransport.RoundTrip(req)
}

// installSourceTransport installs the http client of go-git v5 once, in
// place of the library's (fetch.New leaves a client a host installed).
var installSourceTransport = sync.OnceFunc(func() {
	c := githttp.NewClient(&http.Client{Transport: sourceTransport{}, CheckRedirect: keepOrigin})
	for _, scheme := range []string{"http", "https"} {
		client.InstallProtocol(scheme, c)
	}
})

// maxRedirects is the limit of net/http, which a CheckRedirect replaces.
const maxRedirects = 10

// keepOrigin follows a redirect without the Authorization header when it
// leads to another origin (scheme, host and port) than the first request:
// net/http keeps it on the same host name whatever the scheme or the port.
func keepOrigin(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return errors.New("too many redirects")
	}

	if len(via) > 0 && originOf(req.URL) != originOf(via[0].URL) {
		req.Header.Del("Authorization")
	}

	return nil
}

// originOf is the origin of a URL, its default port written out.
func originOf(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)

	port := "80"
	if scheme == "https" {
		port = "443"
	}

	return scheme + "://" + strings.ToLower(u.Hostname()) + ":" + cmp.Or(u.Port(), port)
}

// UserSourceCache is the cache of the sources of the stacks the CLI packs:
// norca-deployer/rigger in the cache directory of the user; "" (a
// temporary cache per pack) when the user has none.
func UserSourceCache() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}

	return filepath.Join(dir, "norca-deployer", "rigger")
}

// RiggerCredentials are the credentials of a git repository that the
// rigger program has: an ssh repository authenticates with the keys of the
// ssh agent; one over https with those of the environment
// (RIGGER_GIT_USERNAME and RIGGER_GIT_PASSWORD when its host is the one
// RIGGER_GIT_HOST names), else those rigger login keeps for its host, over
// https only (http on localhost).
func RiggerCredentials(_ context.Context, repository string) (*fetch.Credentials, error) {
	return Sources{Environment: true, Login: true}.credentials(repository)
}

// credentials are those of a git repository the sources take, as
// RiggerCredentials finds them: the ssh agent and rigger login only with
// Login, the environment only with Environment.
func (s Sources) credentials(repository string) (*fetch.Credentials, error) {
	if fetch.SSHRepository(repository) {
		if !s.Login {
			return nil, nil
		}

		return &fetch.Credentials{SSHAgent: true}, nil
	}

	user, password, ok, err := s.lookup(credstore.Git, fetch.RepositoryURL(repository))
	if err != nil || !ok {
		return nil, err
	}

	return &fetch.Credentials{Username: user, Password: password}, nil
}

// lookup returns the credentials of the kind for a request to address that
// the sources take: those of the environment first (Environment), then
// those rigger login keeps (Login: credstore, the file of
// RIGGER_CREDENTIALS_FILE or of the user).
func (s Sources) lookup(kind credstore.Kind, address string) (user, password string, ok bool, err error) {
	if s.Environment {
		if user, password, ok, err = envCredentials(string(kind), address); err != nil || ok {
			return user, password, ok, err
		}
	}

	if !s.Login {
		return "", "", false, nil
	}

	store, err := credstore.Default()
	if err != nil {
		return "", "", false, fmt.Errorf("the credentials of rigger login: %w", err)
	}

	return store.Lookup(kind, address)
}

// envCredentials are the credentials of the environment for a request to
// address, a URL or a host (then https), of the kind GIT or OCI: those of
// RIGGER_<kind>_USERNAME and _PASSWORD when _HOST names its host. ok is
// false for another host.
func envCredentials(kind, address string) (user, password string, ok bool, err error) {
	prefix := "RIGGER_" + kind + "_"

	password = os.Getenv(prefix + "PASSWORD")
	if password == "" {
		return "", "", false, nil
	}

	named := os.Getenv(prefix + "HOST")
	if named == "" {
		return "", "", false, fmt.Errorf("%sPASSWORD is set without %sHOST: name the one host it is for", prefix, prefix)
	}

	_, bound, err := credentialOrigin(named)
	if err != nil {
		return "", "", false, fmt.Errorf("%sHOST: %w", prefix, err)
	}

	scheme, host, err := credentialOrigin(address)
	if err != nil || host != bound {
		return "", "", false, err
	}

	if scheme != "https" && !isLocalhost(host) {
		return "", "", false, fmt.Errorf("the credentials of %s go over https only, and this address is %s", host, scheme)
	}

	return os.Getenv(prefix + "USERNAME"), password, true, nil
}

// credentialOrigin is the scheme and the host of an address (https when it
// names none), the port written only when it is not the default one.
func credentialOrigin(address string) (scheme, host string, err error) {
	if !strings.Contains(address, "://") {
		address = "https://" + address
	}

	u, err := url.Parse(address)
	if err != nil || u.Hostname() == "" {
		// The error of url.Parse quotes the address, which may hold a
		// secret.
		return "", "", errors.New("not a host or a URL of one")
	}

	scheme, host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	if p := u.Port(); (scheme == "https" && p == "443") || (scheme == "http" && p == "80") {
		host = strings.ToLower(u.Hostname())
	}

	return scheme, host, nil
}

// isLocalhost reports whether host (with its port) is this machine.
func isLocalhost(host string) bool {
	name := host
	if u, err := url.Parse("http://" + host); err == nil {
		name = u.Hostname()
	}

	return name == "localhost" || name == "127.0.0.1" || name == "::1"
}
