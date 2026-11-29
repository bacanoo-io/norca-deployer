// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/netpath"
)

// fakeAgent is a TLS endpoint like the API of a region: agent self, a
// blocking query of namespaces, and an event stream that sends a heartbeat
// unless it buffers.
func fakeAgent(t *testing.T, client bool, buffers bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/agent/self":
			clientPart := ""
			if client {
				clientPart = `,"Client":{"Enabled":true}`
			}
			_, _ = io.WriteString(w, `{"config":{"Region":"eu-1"`+clientPart+`},"member":{"Name":"server-1"},"norca_version":"1.6.5"}`)
		case "/v1/namespaces":
			w.Header().Set("X-Nomad-Index", "42")
			if wait := r.URL.Query().Get("wait"); wait != "" {
				d, _ := time.ParseDuration(wait)
				select {
				case <-time.After(d):
				case <-r.Context().Done():
					return
				}
			}
			_, _ = io.WriteString(w, `[]`)
		case "/v1/event/stream":
			w.WriteHeader(http.StatusOK)
			if !buffers {
				_, _ = io.WriteString(w, "{}\n")
				w.(http.Flusher).Flush()
			}
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// cuttingDialer cuts a connection that read nothing for idle, as a proxy
// does.
type cuttingDialer struct{ idle time.Duration }

func (d cuttingDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return &cutConn{Conn: c, idle: d.idle}, nil
}

type cutConn struct {
	net.Conn
	idle time.Duration
}

func (c *cutConn) Read(b []byte) (int, error) {
	_ = c.SetReadDeadline(time.Now().Add(c.idle))
	return c.Conn.Read(b)
}

func probeOf(t *testing.T, srv *httptest.Server, pl *Placement, wait time.Duration) *ProbeResult {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	c, _ := gitops.NewHTTPClient(srv.URL, "", "", false)
	pemCert := string(pemOf(srv.Certificate().Raw))
	if err := c.Over(pl.Path, pemCert, false, pl.TLSServerName); err != nil {
		t.Fatal(err)
	}
	return Probe(t.Context(), ProbeOptions{Region: "eu-1", Address: srv.URL, Placement: pl, Client: c, RootCAs: pool, Wait: wait})
}

func TestProbe(t *testing.T) {
	eventStreamProbe = 2 * time.Second
	t.Cleanup(func() { eventStreamProbe = eventStreamWait })

	srv := fakeAgent(t, false, false)
	r := probeOf(t, srv, &Placement{Type: PlacementProxy, Path: netpath.Direct(), Inbound: InboundNone}, time.Second)
	if r.Failed() || !r.TLS.OK || !strings.Contains(r.Identity.Detail, "agent server-1 of the region eu-1, Norca 1.6.5") ||
		!r.Blocking.OK || r.MaxWait != "1s" || !r.EventStream.OK || !strings.Contains(r.SourceChanges, "polling only") {
		t.Fatalf("all fine: %+v", r)
	}

	// The certificate of httptest names example.com: another name says
	// which it has.
	r = probeOf(t, srv, &Placement{Type: PlacementProxy, Path: netpath.Direct(), TLSServerName: "server.eu-1.norca"}, time.Second)
	if r.TLS.OK || !strings.Contains(r.TLS.Detail, "does not name server.eu-1.norca; it names example.com") || !r.Identity.Skipped {
		t.Fatalf("a wrong name: %+v", r)
	}

	// A proxy that cuts idle connections after 1s cuts a 2s blocking query.
	r = probeOf(t, srv, &Placement{Type: PlacementProxy, Path: &netpath.Path{Dialer: cuttingDialer{idle: time.Second}}}, 2*time.Second)
	if r.Blocking.OK || !strings.Contains(r.Blocking.Detail, "was cut after") {
		t.Fatalf("a cutting proxy: %+v", r.Blocking)
	}

	// A buffering proxy swallows the heartbeat.
	buffering := fakeAgent(t, false, true)
	r = probeOf(t, buffering, &Placement{Type: PlacementProxy, Path: netpath.Direct()}, time.Second)
	if r.EventStream.OK || !strings.Contains(r.EventStream.Detail, "a proxy buffers it") {
		t.Fatalf("a buffering proxy: %+v", r.EventStream)
	}

	// Placement node needs a client agent.
	r = probeOf(t, srv, &Placement{Type: PlacementNode, Path: netpath.Direct()}, time.Second)
	if r.Identity.OK || !strings.Contains(r.Identity.Detail, "is no client") {
		t.Fatalf("node without a client: %+v", r.Identity)
	}
	if r = probeOf(t, fakeAgent(t, true, false), &Placement{Type: PlacementNode, Path: netpath.Direct()}, time.Second); !r.Identity.OK {
		t.Fatalf("node with a client: %+v", r.Identity)
	}
}

// placement.json keeps a record per region; a changed placement makes it
// stale.
func TestRemember(t *testing.T) {
	file := filepath.Join(t.TempDir(), "cache", "placement.json")
	cfg := &Config{Regions: []RegionConfig{{Name: "eu-1", Address: "https://10.0.0.1:4646"}}}
	hash := cfg.PlacementHash(&cfg.Regions[0], "", "")

	if err := Remember(file, &ProbeResult{Region: "eu-1", Path: "direct", ConfigHash: hash}); err != nil {
		t.Fatal(err)
	}
	if err := Remember(file, &ProbeResult{Region: "us-1", Path: "direct"}); err != nil {
		t.Fatal(err)
	}
	if r := Remembered(file, "eu-1", hash); r == nil || r.Path != "direct" {
		t.Fatalf("remembered %+v", r)
	}
	if r := Remembered(file, "eu-1", cfg.PlacementHash(&cfg.Regions[0], "", "corp")); r != nil {
		t.Fatal("a changed placement is still remembered")
	}
}

func pemOf(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
