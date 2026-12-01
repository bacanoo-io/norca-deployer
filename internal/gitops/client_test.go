// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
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
// It returns its address and the PEM of its own CA.
func mutualTLSServer(t *testing.T, clientCA *x509.Certificate) (string, string) {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{}"))
	}))
	pool := x509.NewCertPool()
	pool.AddCert(clientCA)
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.URL, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
}

// A cluster that verifies its clients takes the client of gitops run and
// the daemon when it presents a certificate (review G6.2).
func TestHTTPClient_PresentsAClientCertificate(t *testing.T) {
	ca, certPEM, keyPEM := clientCertificate(t)
	addr, serverCA := mutualTLSServer(t, ca)

	without, err := NewHTTPClient(addr, "", serverCA, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := without.API(t.Context(), http.MethodGet, "/v1/agent/self", nil); err == nil {
		t.Fatal("the server must refuse a client without a certificate")
	}

	c, err := NewHTTPClient(addr, "", serverCA, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.UseClientCertificate(certPEM, keyPEM); err != nil {
		t.Fatal(err)
	}
	if code, _, err := c.API(t.Context(), http.MethodGet, "/v1/agent/self", nil); err != nil || code != http.StatusOK {
		t.Fatalf("code %d, %v", code, err)
	}

	if err := c.UseClientCertificate(certPEM, []byte("not a key")); err == nil {
		t.Fatal("a key that does not parse must be an error")
	}
}
