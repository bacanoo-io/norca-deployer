// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/netpath"
)

// maxAnswerBytes bounds the answer of the API that is read: a plan of a
// large stack fits many times.
const maxAnswerBytes = 64 << 20

// APIClient calls the HTTP API of a Norca cluster.
type APIClient interface {
	API(ctx context.Context, method, path string, body []byte) (int, string, error)
}

// HTTPClient is an APIClient over HTTP.
type HTTPClient struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
	// Fence, when set, is asked right before every request that is not a
	// GET, which is sent only when it returns nil: norca-gitops fences the
	// plans, applies and other changes of a run with its leadership. A copy
	// of the client (a scoped token) keeps it.
	Fence func(ctx context.Context) error

	// cert is the client certificate the client presents, for a cluster
	// that verifies its clients; nil presents none.
	cert *tls.Certificate
}

// NewHTTPClient returns a client of a cluster. A request is bound by its
// context: the log of an operation is waited for.
func NewHTTPClient(baseURL, token, caPEM string, insecure bool) (*HTTPClient, error) {
	c := &HTTPClient{BaseURL: strings.TrimRight(baseURL, "/"), Token: token, HTTP: &http.Client{}}
	if caPEM != "" || insecure {
		cfg := &tls.Config{InsecureSkipVerify: insecure} //nolint:gosec // G402: --norca-insecure-skip-tls-verify is the user's explicit choice
		if caPEM != "" {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM([]byte(caPEM)) {
				return nil, errors.New("the CA certificate of the cluster has no certificates")
			}
			cfg.RootCAs = pool
		}
		c.HTTP.Transport = &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: cfg}
	}
	return c, nil
}

// agentDialTimeout bounds the dial of the local agent's socket.
const agentDialTimeout = 10 * time.Second

// AgentEndpoint returns the base URL and the HTTP client of the API of the
// local agent at addr: an http(s) URL, or a unix socket
// (unix:///path/to/api.sock, the task API socket of a job with its workload
// identity), as the controller SDK takes NORCA_ADDR. The path after unix://
// is taken as it is, a Windows drive path too. The client uses no proxy: a
// token sent to the local agent never passes through one. Share the client
// between requests: it keeps its connections.
func AgentEndpoint(addr string) (string, *http.Client, error) {
	transport := &http.Transport{}
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = t.Clone()
	}

	transport.Proxy = nil

	if socket, ok := strings.CutPrefix(addr, "unix://"); ok {
		if socket == "" {
			return "", nil, errors.New("the agent address unix:// names no socket")
		}

		dialer := &net.Dialer{Timeout: agentDialTimeout}
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		}

		// The host of the URL only fills the request line: the socket is
		// dialed whatever it says.
		return "http://127.0.0.1", &http.Client{Transport: transport}, nil
	}

	u, err := url.Parse(addr)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", nil, fmt.Errorf("the agent address %q is neither an http(s) URL nor a unix:// socket", SanitizeURL(addr))
	}

	return strings.TrimRight(addr, "/"), &http.Client{Transport: transport}, nil
}

// Over sends the requests of the client through a path of the connection
// layer, the endpoint's certificate checked with caPEM (else the system
// CAs) against serverName (else the host of the address).
func (c *HTTPClient) Over(p *netpath.Path, caPEM string, insecure bool, serverName string) error {
	cfg := &tls.Config{InsecureSkipVerify: insecure, ServerName: serverName, MinVersion: tls.VersionTLS12} //nolint:gosec // G402: --norca-insecure-skip-tls-verify is the user's explicit choice
	if c.cert != nil {
		cfg.Certificates = []tls.Certificate{*c.cert}
	}
	if caPEM != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(caPEM)) {
			return errors.New("the CA certificate of the cluster has no certificates")
		}
		cfg.RootCAs = pool
	}
	c.HTTP.Transport = netpath.Transport(p, cfg)
	return nil
}

// UseClientCertificate has the client present a certificate, for a cluster
// whose API verifies its clients (security.verify_https_client): the PEM of
// the certificate and of its key. It applies to the transport the client
// has and to the one Over sets later.
func (c *HTTPClient) UseClientCertificate(certPEM, keyPEM []byte) error {
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return fmt.Errorf("the client certificate of the cluster: %w", err)
	}
	c.cert = &cert

	t, ok := c.HTTP.Transport.(*http.Transport)
	if !ok || t == nil {
		t = &http.Transport{Proxy: http.ProxyFromEnvironment}
		c.HTTP.Transport = t
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if t.TLSClientConfig != nil {
		cfg = t.TLSClientConfig.Clone()
	}
	cfg.Certificates = []tls.Certificate{cert}
	t.TLSClientConfig = cfg
	return nil
}

// API sends a request to the cluster.
func (c *HTTPClient) API(ctx context.Context, method, path string, body []byte) (int, string, error) {
	if c.Fence != nil && method != http.MethodGet {
		if err := c.Fence(ctx); err != nil {
			return 0, "", err
		}
	}
	// The address is the cluster the operator names (a flag, the plan).
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bytes.NewReader(body)) //nolint:gosec // G704: the operator's own address
	if err != nil {
		return 0, "", err
	}
	if c.Token != "" {
		req.Header.Set("X-Nomad-Token", c.Token)
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req) //nolint:gosec // G704: the operator's own address
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()

	out, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if err != nil {
		return 0, "", fmt.Errorf("reading the answer of %s %s: %w", method, strings.SplitN(path, "?", 2)[0], err)
	}
	return resp.StatusCode, string(out), nil
}
