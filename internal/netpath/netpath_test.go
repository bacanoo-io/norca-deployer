// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package netpath

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func pemEncode(b *pem.Block) []byte { return pem.EncodeToMemory(b) }

// endpoint is a TLS server like the API of a region: the client checks
// its certificate, so TLS goes end to end through each hop.
func endpoint(t *testing.T) (*httptest.Server, *tls.Config) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello "+r.URL.Path)
	}))
	t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return srv, &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
}

func get(t *testing.T, p *Path, tlsCfg *tls.Config, target string) (string, error) {
	t.Helper()
	client := &http.Client{Transport: Transport(p, tlsCfg), Timeout: 10 * time.Second}
	resp, err := client.Get(target + "/v1/agent/self")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return string(body), err
}

func TestPaths(t *testing.T) {
	srv, tlsCfg := endpoint(t)
	bastion := startBastion(t)
	connect := &connectProxy{user: "svc", pass: "s3cret"}
	socks := &socksServer{user: "svc", pass: "s3cret"}

	for _, tc := range []struct {
		name    string
		profile *Profile
		used    func() int32
	}{
		{"direct", nil, nil},
		{"http connect", &Profile{Name: "corp", Type: TypeHTTP, URL: startConnectProxy(t, connect), Username: "svc", Password: "s3cret"}, connect.tunnels.Load},
		{"socks5", &Profile{Name: "socks", Type: TypeSOCKS5, URL: startSOCKS5(t, socks), Username: "svc", Password: "s3cret"}, nil},
		{"ssh bastion", &Profile{Name: "bastion", Type: TypeSSH, Host: strings.Split(bastion.addr, ":")[0], SSHPort: port(t, bastion.addr),
			SSHUser: "deploy", SSHKeyPath: bastion.keyFile, KnownHostsFile: bastion.knownHosts, HostKeyChecking: "strict"}, bastion.channels.Load},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := New(tc.profile)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			var before int32
			if tc.used != nil {
				before = tc.used()
			}
			body, err := get(t, p, tlsCfg, srv.URL)
			if err != nil || body != "hello /v1/agent/self" {
				t.Fatalf("got %q, %v", body, err)
			}
			if tc.used != nil && tc.used() == before {
				t.Fatalf("the request did not take the %s", p.Name())
			}
		})
	}
}

func port(t *testing.T, addr string) int {
	t.Helper()
	_, p, _ := net.SplitHostPort(addr)
	n := 0
	for _, c := range p {
		n = n*10 + int(c-'0')
	}
	return n
}

// What a proxy refuses is said with the likely cause; the password of a
// proxy URL never shows.
func TestConnectRefusals(t *testing.T) {
	srv, tlsCfg := endpoint(t)
	proxyURL := startConnectProxy(t, &connectProxy{user: "svc", pass: "s3cret"})

	p, _ := New(&Profile{Name: "corp", Type: TypeHTTP, URL: proxyURL})
	if _, err := get(t, p, tlsCfg, srv.URL); err == nil || !strings.Contains(err.Error(), "the proxy wants credentials") {
		t.Fatalf("no credentials: %v", err)
	}

	onlyTLSPort := startConnectProxy(t, &connectProxy{ports: []string{"443"}})
	p, _ = New(&Profile{Name: "corp", Type: TypeHTTP, URL: onlyTLSPort})
	if _, err := get(t, p, tlsCfg, srv.URL); err == nil || !strings.Contains(err.Error(), "CONNECT to port 443 only") {
		t.Fatalf("a port the proxy refuses: %v", err)
	}

	if _, err := New(&Profile{Name: "corp", Type: TypeHTTP, URL: "socks5://user:hunter2@proxy:1080"}); err == nil ||
		!strings.Contains(err.Error(), "does not fit the type http") || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("a scheme of another type: %v", err)
	}
	if _, err := New(&Profile{Name: "x", Type: "pac"}); err == nil {
		t.Fatal("an unknown type")
	}
}

// A socks5 proxy resolves the names by default; remote_dns = false
// resolves them here.
func TestSOCKS5RemoteDNS(t *testing.T) {
	srv, _ := endpoint(t)
	_, p, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	socks := &socksServer{}
	proxyURL := startSOCKS5(t, socks)

	path, _ := New(&Profile{Name: "s", Type: TypeSOCKS5, URL: proxyURL})
	conn, err := path.DialContext(context.Background(), "tcp", "api.norca.test:"+p)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if len(socks.names) != 1 || socks.names[0] != "api.norca.test" {
		t.Fatalf("names at the proxy %v", socks.names)
	}

	// The name resolves here to an IPv6 address first, where the endpoint
	// does not listen (as localhost does on hosts with IPv6), then to the
	// IPv4 one: the second is tried.
	lookupIPAddr = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("::1")}, {IP: net.ParseIP("127.0.0.1")}}, nil
	}
	t.Cleanup(func() { lookupIPAddr = net.DefaultResolver.LookupIPAddr })
	path, _ = New(&Profile{Name: "s", Type: TypeSOCKS5, URL: proxyURL, RemoteDNS: new(false)})
	conn, err = path.DialContext(context.Background(), "tcp", "api.local.test:"+p)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if len(socks.names) != 1 {
		t.Fatalf("a name went to the proxy: %v", socks.names)
	}
}

// no_proxy names hosts reached directly; use_env reads the variables.
func TestBypassAndEnv(t *testing.T) {
	for _, tc := range []struct {
		addr string
		want bool
	}{
		{"10.0.0.11:4646", true}, {"10.1.0.1:4646", false}, {"git.internal:443", true}, {"internal:443", false},
		{"api.corp.example:443", true}, {"corp.example:443", true}, {"127.0.0.1:8500", true}, {"127.0.0.1:4646", false},
		{"Server.EU-1.norca:4646", true},
	} {
		got := Bypass([]string{"10.0.0.0/24", "*.internal", ".corp.example", "127.0.0.1:8500", "server.eu-1.norca"}, tc.addr)
		if got != tc.want {
			t.Errorf("%s: %v, want %v", tc.addr, got, tc.want)
		}
	}

	srv, tlsCfg := endpoint(t)
	connect := &connectProxy{}
	proxyURL := startConnectProxy(t, connect)
	t.Setenv("HTTPS_PROXY", proxyURL)
	t.Setenv("NO_PROXY", "")
	p, err := New(&Profile{Name: "env", Type: TypeHTTP, UseEnv: true})
	if err != nil {
		t.Fatal(err)
	}
	// httpproxy never proxies a loopback address: a name the test proxy
	// maps to it is used, and the certificate of the endpoint does not
	// name it.
	target := strings.Replace(srv.URL, "127.0.0.1", "api.norca.test", 1)
	if _, err := get(t, p, tlsCfg, target); err != nil && !strings.Contains(err.Error(), "certificate") {
		t.Fatal(err)
	}
	if connect.tunnels.Load() == 0 {
		t.Fatal("use_env did not take HTTPS_PROXY")
	}
}

// A proxy that cuts idle tunnels: the transport does not reuse a
// connection longer than three quarters of the known idle_timeout.
func TestIdleTimeoutTransport(t *testing.T) {
	p, _ := New(&Profile{Name: "corp", Type: TypeHTTP, URL: "http://127.0.0.1:1", IdleTimeout: 40 * time.Second})
	if got := Transport(p, nil).IdleConnTimeout; got != 30*time.Second {
		t.Fatalf("idle %s", got)
	}
}

// The CA of a proxy that inspects TLS is trusted next to the CA of the
// cluster: with both, the certificates of the proxy were refused as of an
// unknown authority (doc/errors.md 5.5).
func TestTransportTrustsTheProxyCANextToTheClusterCA(t *testing.T) {
	cluster, clusterTLS := endpoint(t)
	// A server with a certificate of its own, as the proxy shows.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "proxy"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	proxied := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	proxied.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	proxied.StartTLS()
	t.Cleanup(proxied.Close)
	proxyCA := string(pemEncode(&pem.Block{Type: "CERTIFICATE", Bytes: der}))

	p := Direct()
	p.Profile = &Profile{Name: "corp", CACertPEM: proxyCA}
	client := &http.Client{Transport: Transport(p, clusterTLS), Timeout: 10 * time.Second}
	for name, srv := range map[string]*httptest.Server{"the cluster": cluster, "the proxy's certificate": proxied} {
		resp, err := client.Get(srv.URL + "/x")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		_ = resp.Body.Close()
	}
}
