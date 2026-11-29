// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"net"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/netpath"
)

// countingDialer dials directly and counts.
type countingDialer struct{ dials atomic.Int32 }

func (d *countingDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	d.dials.Add(1)
	return (&net.Dialer{}).DialContext(ctx, network, addr)
}

// The Git flow and the API take the path of the connection layer, and
// the proxy variables of the environment no longer do.
func TestFlowsTakeThePath(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")

	d := &countingDialer{}
	path := &netpath.Path{Dialer: d}

	srv := newTarballServer(t)
	opts := &FetchOptions{Provider: "forgejo", URL: srv + "/o/r.git", Branch: "main", Path: path}
	res, err := FetchStackInMemory(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Files["stack.hcl"] == nil || d.dials.Load() == 0 {
		t.Fatalf("files %v, dials %d", len(res.Files), d.dials.Load())
	}

	api := &countingDialer{}
	c, _ := NewHTTPClient(srv, "", "", false)
	if err := c.Over(&netpath.Path{Dialer: api}, "", false, ""); err != nil {
		t.Fatal(err)
	}
	if status, _, err := c.API(t.Context(), http.MethodGet, "/v1/agent/self", nil); err != nil || status != http.StatusOK || api.dials.Load() == 0 {
		t.Fatalf("api: %d, %v, dials %d", status, err, api.dials.Load())
	}
}
