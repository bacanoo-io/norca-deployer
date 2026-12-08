// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// clientCertificate makes a self-signed client certificate and returns it
// with its PEM files.
func clientCertificate(t *testing.T) (cert *x509.Certificate, certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "operator"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err = x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

// mutualTLSServer is an API that verifies its clients against the
// certificate given, as a cluster with security.verify_https_client does.
// It returns its address, the PEM of its own CA, and the dialer that
// reaches it: it listens in memory, not on a port, so a program that
// intercepts the TLS of the machine (the HTTPS scanning of a virus
// scanner re-signs connections to 127.0.0.1 with its own CA) cannot come
// between the client and it.
func mutualTLSServer(t *testing.T, clientCA *x509.Certificate) (string, string, func(context.Context, string, string) (net.Conn, error)) {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{}"))
	}))
	l := newPipeListener()
	_ = srv.Listener.Close()
	srv.Listener = l
	pool := x509.NewCertPool()
	pool.AddCert(clientCA)
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.URL, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})), l.dial
}

// pipeListener is a listener in memory: dial hands it one end of a
// net.Pipe.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

// Addr is the address of the URL of the server: the name its certificate
// (the one of httptest) is valid for.
func (l *pipeListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443}
}

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// overPipe has the transport of c dial dial: the TLS of the client is
// still the one NewHTTPClient and UseClientCertificate made.
func overPipe(t *testing.T, c *HTTPClient, dial func(context.Context, string, string) (net.Conn, error)) {
	t.Helper()
	tr, ok := c.HTTP.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("the client has no *http.Transport: %T", c.HTTP.Transport)
	}
	tr.DialContext = dial
	tr.Proxy = nil
}

// A cluster that verifies its clients takes the client of gitops run and
// the daemon when it presents a certificate (review G6.2).
func TestHTTPClient_PresentsAClientCertificate(t *testing.T) {
	ca, certPEM, keyPEM := clientCertificate(t)
	addr, serverCA, dial := mutualTLSServer(t, ca)

	without, err := NewHTTPClient(addr, "", serverCA, false)
	if err != nil {
		t.Fatal(err)
	}
	overPipe(t, without, dial)
	// The server refuses it: the error is not the client's own check of
	// the server (which a program that re-signs the connection fails).
	// Over a pipe, which has no buffer, the server's alert may be lost
	// to its close, so the error is not matched by its text.
	_, _, err = without.API(t.Context(), http.MethodGet, "/v1/agent/self", nil)
	if verr, ok := errors.AsType[*tls.CertificateVerificationError](err); err == nil || ok {
		t.Fatalf("the server must refuse a client without a certificate: %v (the client's check: %v)", err, verr)
	}

	c, err := NewHTTPClient(addr, "", serverCA, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.UseClientCertificate(certPEM, keyPEM); err != nil {
		t.Fatal(err)
	}
	overPipe(t, c, dial)
	if code, _, err := c.API(t.Context(), http.MethodGet, "/v1/agent/self", nil); err != nil || code != http.StatusOK {
		t.Fatalf("code %d, %v", code, err)
	}

	if err := c.UseClientCertificate(certPEM, []byte("not a key")); err == nil {
		t.Fatal("a key that does not parse must be an error")
	}
}

// The task API socket of a job (unix://<secrets>/api.sock) is an agent
// address too: a client over it sends its own token there.
func TestAgentEndpoint_UnixSocket(t *testing.T) {
	t.Parallel()

	socket := filepath.Join(t.TempDir(), "api.sock")

	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}

	tokens := make(chan string, 1)
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokens <- r.Header.Get("X-Nomad-Token")
		_, _ = w.Write([]byte(r.URL.Path))
	})}

	go func() { _ = srv.Serve(l) }()

	t.Cleanup(func() { _ = srv.Close() })

	base, hc, err := AgentEndpoint("unix://" + socket)
	if err != nil {
		t.Fatal(err)
	}

	c := &HTTPClient{BaseURL: base, Token: "binding-token", HTTP: hc}

	code, body, err := c.API(t.Context(), http.MethodGet, "/v1/agent/self", nil)
	if err != nil || code != http.StatusOK || body != "/v1/agent/self" {
		t.Fatalf("over the socket: %d %q %v", code, body, err)
	}

	if got := <-tokens; got != "binding-token" {
		t.Errorf("token %q, want the client's", got)
	}
}

func TestAgentEndpoint_Addresses(t *testing.T) {
	t.Parallel()

	base, hc, err := AgentEndpoint("http://127.0.0.1:4646/")
	if err != nil || base != "http://127.0.0.1:4646" || hc == nil {
		t.Fatalf("an http address: %q %v %v", base, hc, err)
	}

	if tr, ok := hc.Transport.(*http.Transport); !ok || tr.Proxy != nil {
		t.Errorf("the client of the local agent must use no proxy: %#v", hc.Transport)
	}

	for _, addr := range []string{"", "unix://", "127.0.0.1:4646", "ftp://agent"} {
		if _, _, err := AgentEndpoint(addr); err == nil {
			t.Errorf("%q: want an error", addr)
		}
	}
}

// A fence that refuses stops every request but a GET before it is sent;
// a copy of the client (a scoped token) keeps the fence.
func TestHTTPClient_Fence(t *testing.T) {
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
	}))
	t.Cleanup(srv.Close)

	refused := errors.New("not the leader")
	c := &HTTPClient{BaseURL: srv.URL, HTTP: srv.Client(), Fence: func(context.Context) error { return refused }}
	scoped := *c
	scoped.Token = "scoped"

	for _, client := range []*HTTPClient{c, &scoped} {
		for _, method := range []string{http.MethodPut, http.MethodPost, http.MethodDelete} {
			if _, _, err := client.API(t.Context(), method, "/v1/rigger/stack/apply", nil); !errors.Is(err, refused) {
				t.Fatalf("%s = %v, want the fence's error", method, err)
			}
		}
		if status, _, err := client.API(t.Context(), http.MethodGet, "/v1/releases", nil); err != nil || status != http.StatusOK {
			t.Fatalf("GET = %d, %v", status, err)
		}
	}
	if len(methods) != 2 || methods[0] != http.MethodGet || methods[1] != http.MethodGet {
		t.Fatalf("sent %v, want the two GETs only", methods)
	}
}
