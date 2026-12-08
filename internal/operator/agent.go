// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

// agentEndpoint is gitops.AgentEndpoint with the TLS settings of the SDK
// configuration (NORCA_CACERT, NORCA_CLIENT_CERT, NORCA_TLS_SERVER_NAME,
// ...) for an https address; the socket of the task API takes none.
func agentEndpoint(addr string, tlsConf *api.TLSConfig) (string, *http.Client, error) {
	base, hc, err := gitops.AgentEndpoint(addr)
	if err != nil || tlsConf == nil || !strings.HasPrefix(addr, "https://") {
		return base, hc, err
	}

	transport, ok := hc.Transport.(*http.Transport)
	if !ok {
		return "", nil, errors.New("the client of the agent has no transport of its own")
	}
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	if err := api.ConfigureTLS(hc, tlsConf); err != nil {
		return "", nil, fmt.Errorf("the TLS of the agent %s: %w", gitops.SanitizeURL(addr), err)
	}

	return base, hc, nil
}
