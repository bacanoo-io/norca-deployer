// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
)

// The clients of the runs reach an agent at an https NORCA_ADDR with the
// TLS settings of the SDK configuration: its CA (NORCA_CACERT), its client
// certificate and server name (doc/errors.md 5.5).
func TestAgentEndpointTakesTheTLSOfTheSDK(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})

	base, hc, err := agentEndpoint(srv.URL, &api.TLSConfig{CACertPEM: ca})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := hc.Get(base + "/v1/agent/self")
	if err != nil {
		t.Fatalf("the agent at %s: %v", base, err)
	}
	_ = resp.Body.Close()

	// The socket of the task API takes no TLS.
	if _, _, err := agentEndpoint("unix:///run/secrets/api.sock", &api.TLSConfig{CACertPEM: ca}); err != nil {
		t.Fatal(err)
	}
}
