// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"maps"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

const rotationState = "certs/ca-rotation.json"

// managedCA is a plan whose CA an apply made.
func managedCA(t *testing.T, text string, vault *crypto.Vault) *config.DeploymentPlan {
	t.Helper()
	plan := loadPlan(t, text)
	r := storeRunner(plan, vault)
	r.Out = io.Discard
	if err := r.initPKI(); err != nil {
		t.Fatal(err)
	}
	return plan
}

// configuredCA is a plan that names its CA, with the files of a next one beside it.
func configuredCA(t *testing.T, text string) (*config.DeploymentPlan, RotateCAOptions) {
	t.Helper()
	plan := loadPlan(t, text)
	for cert, key := range map[string]string{ownCACert: ownCAKey, nextCACert: nextCAKey} {
		ca, err := pki.NewCA(cert, 10, nil)
		if err != nil {
			t.Fatal(err)
		}
		writeFiles(t, plan.BaseDir(), map[string]string{cert: string(ca.CertPEM), key: string(ca.KeyPEM)})
	}
	if plan.Security.PKI == nil {
		plan.Security.PKI = &config.PKIConfig{}
	}
	plan.Security.PKI.CACertPath, plan.Security.PKI.CAKeyPath = ownCACert, ownCAKey
	return plan, RotateCAOptions{CACert: filepath.Join(plan.BaseDir(), nextCACert), CAKey: filepath.Join(plan.BaseDir(), nextCAKey)}
}

func readRotation(t *testing.T, plan *config.DeploymentPlan, vault *crypto.Vault) *caRotation {
	t.Helper()
	rot, err := newCARotationFiles(plan, state.OpenReadOnly(plan, vault), true).read()
	if err != nil {
		t.Fatal(err)
	}
	return rot
}

// onlyBelow is the part of dirTree below one directory.
func onlyBelow(tree map[string]string, dir string) map[string]string {
	maps.DeleteFunc(tree, func(path, _ string) bool { return !strings.HasPrefix(path, dir) })
	return tree
}

// rotateOrCancel begins a rotation, or gives it up. No node answers, so a cancel asks.
func rotateOrCancel(plan *config.DeploymentPlan, vault *crypto.Vault, cancel bool) (*CARotationReport, error) {
	if !cancel {
		return rotateCA(plan, vault, RotateCAOptions{}, time.Now())
	}
	r := NewRunner(plan, vault)
	r.connect = func(*config.NodeConfig) (connector.Connector, error) { return nil, errors.New("away") }
	return r.CancelCARotation(context.Background(), func([]string, string) bool { return true })
}

func TestRotateCA(t *testing.T) {
	for name, vault := range map[string]*crypto.Vault{"master key": testVault(t), "plain text": nil} {
		t.Run(name, func(t *testing.T) {
			plan := managedCA(t, spiffePlan, vault)
			certPath, keyPath, _ := caPaths(plan)
			oldCert, oldKey := readFile(t, certPath), readFile(t, keyPath)
			now := time.Now()
			res, err := rotateCA(plan, vault, RotateCAOptions{}, now)
			if err != nil {
				t.Fatal(err)
			}
			rot := readRotation(t, plan, vault)
			if rot == nil || rot.Step != caPrepared || rot.Configured || rot.Immediately || rot.LostKey || !rot.StartedAt.Equal(now) {
				t.Fatalf("got %+v", rot)
			}
			if want := "prod Root CA " + now.UTC().Format("2006"); rot.next.Subject.CommonName != want || res.Next.Name != want {
				t.Errorf("the next CA is %q, %q, want %q", rot.next.Subject.CommonName, res.Next.Name, want)
			}
			if left := rot.next.NotAfter.Sub(now); left < 9*365*24*time.Hour {
				t.Errorf("the next CA lives %v", left)
			}
			if got := pki.SPIFFEIDs(rot.next); !slices.Equal(got, []string{"spiffe://prod.example"}) {
				t.Errorf("the SPIFFE IDs of the next CA are %q", got)
			}
			if res.Step != "prepared" || res.Old.Name != "prod Root CA" || res.PlainKey != (vault == nil) || res.Ended ||
				!res.Old.NotAfter.Equal(rot.old.NotAfter) || !res.Next.NotAfter.Equal(rot.next.NotAfter) ||
				!strings.Contains(describeCA(rot.old), res.Old.Fingerprint) || !strings.Contains(describeCA(rot.next), res.Next.Fingerprint) ||
				len(res.Next.Fingerprint) != 95 || !slices.Equal(res.Regions, []string{"eu"}) {
				t.Errorf("got %+v", res)
			}
			for _, f := range res.Files {
				if noLocalFile(f) {
					t.Errorf("%s does not exist", f)
				}
			}
			if len(res.Files) != 3 {
				t.Errorf("files %q", res.Files)
			}
			// The CA of today stays as it is, and the key of the next one is stored like it.
			if readFile(t, certPath) != oldCert || readFile(t, keyPath) != oldKey {
				t.Error("the CA of today was changed")
			}
			nextKey := readFile(t, filepath.Join(filepath.Dir(keyPath), "norca-ca-next-key.pem"))
			if strings.Contains(nextKey, "PRIVATE KEY") != (vault == nil) || strings.HasPrefix(nextKey, crypto.EncryptedPrefix) != (vault != nil) {
				t.Errorf("the key is stored as %.20q", nextKey)
			}
			if _, err := newCARotationFiles(plan, state.OpenReadOnly(plan, vault), true).nextCA(rot); err != nil {
				t.Error(err)
			}
			if os.PathSeparator == '/' { // Windows has no such rights
				for name, want := range map[string]os.FileMode{"norca-ca-next-key.pem": 0o600, caRotationFile: 0o600, "ca-rotation.lock": 0o600} {
					if fi, err := os.Stat(filepath.Join(filepath.Dir(keyPath), name)); err != nil || fi.Mode().Perm() != want {
						t.Errorf("%s: %v, %v", name, fi, err)
					}
				}
			}
			// A second one is refused and changes nothing. The error says how far the first one is.
			before := dirTree(t, plan.BaseDir())
			_, err = rotateCA(plan, vault, RotateCAOptions{}, now)
			for _, want := range []string{"prepared", describeCA(rot.old), describeCA(rot.next), "--cancel"} {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("a second rotation: %v\nwants %q", err, want)
				}
			}
			show, err := ShowCARotation(plan, vault)
			if err != nil || show.Next != res.Next || show.Old != res.Old || show.Step != res.Step || !slices.Equal(show.Files, res.Files) ||
				show.PlainKey != res.PlainKey || !show.StartedAt.Equal(now) {
				t.Errorf("show: %+v, %v", show, err)
			}
			sameTree(t, before, dirTree(t, plan.BaseDir()))
			// The end of it leaves what was there, and an empty lock.
			if res, err = rotateOrCancel(plan, vault, true); err != nil || !res.Ended || res.Next != show.Next {
				t.Fatalf("cancel: %+v, %v", res, err)
			}
			entries, err := os.ReadDir(filepath.Dir(certPath))
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			if want := []string{"ca-rotation.lock", "norca-ca-key.pem", "norca-ca.pem", "retired"}; err != nil || !slices.Equal(names, want) {
				t.Errorf("after the cancel: %q, %v", names, err)
			}
			// The next CA is kept, and its key is as it was: this directory can be an older copy.
			kept := filepath.Join(filepath.Dir(certPath), "retired", "norca-ca-"+rot.Next[:16])
			if want := []string{kept + ".pem", kept + "-key.pem"}; !slices.Equal(res.Retired, want) {
				t.Errorf("the next CA is in %q, want %q", res.Retired, want)
			}
			if readFile(t, kept+"-key.pem") != nextKey || !bytes.Equal([]byte(readFile(t, kept+".pem")), rot.NextPEM) {
				t.Error("the next CA was changed")
			}
			if readFile(t, certPath) != oldCert || readFile(t, keyPath) != oldKey {
				t.Error("the CA of today was changed")
			}
			if show, err = ShowCARotation(plan, vault); show != nil || err != nil {
				t.Errorf("show after the end: %+v, %v", show, err)
			}
		})
	}
}

// Two CAs of one year have other names, so that nobody takes one for the other.
func TestRotateCA_Names(t *testing.T) {
	plan := managedCA(t, spiffePlan, nil)
	certPath, keyPath, _ := caPaths(plan)
	now := time.Now()
	year := now.UTC().Format("2006")
	for _, want := range []string{"prod Root CA " + year, "prod Root CA " + year + "-2", "prod Root CA " + year} {
		if _, err := rotateCA(plan, nil, RotateCAOptions{}, now); err != nil {
			t.Fatal(err)
		}
		f := newCARotationFiles(plan, state.New(plan, nil), false)
		rot := readRotation(t, plan, nil)
		if rot.next.Subject.CommonName != want || rot.next.Issuer.CommonName != want {
			t.Errorf("the name is %q, want %q", rot.next.Subject.CommonName, want)
		}
		for _, to := range []caStep{caTrust, caIssue, caDrop} {
			if err := f.advance(rot, to); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.end(rot); err != nil {
			t.Fatal(err)
		}
		if ca, err := pki.LoadCA(certPath, keyPath); err != nil || !ca.Certificate.Equal(rot.next) {
			t.Fatalf("after the rotation: %v", err)
		}
	}
	// Each CA that was replaced is kept, with its key.
	if retired, err := os.ReadDir(filepath.Join(plan.BaseDir(), "certs", "retired")); err != nil || len(retired) != 6 {
		t.Errorf("%d files in retired, %v", len(retired), err)
	}
}

// The files that the plan names are the user's. No step changes them.
func TestRotateCA_Configured(t *testing.T) {
	vault := testVault(t)
	plan, o := configuredCA(t, spiffePlan)
	own := filepath.Join(plan.BaseDir(), "own")
	before := onlyBelow(dirTree(t, plan.BaseDir()), own)
	unchanged := func() {
		t.Helper()
		sameTree(t, before, onlyBelow(dirTree(t, plan.BaseDir()), own))
	}
	res, err := rotateCA(plan, vault, o, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	unchanged()
	rot := readRotation(t, plan, vault)
	if !rot.Configured || string(rot.NextPEM) != readFile(t, o.CACert) || string(rot.OldPEM) != readFile(t, filepath.Join(own, "ca.pem")) || res.PlainKey {
		t.Errorf("got %+v, %+v", rot, res)
	}
	copies := RotateCAOptions{CACert: filepath.Join(plan.BaseDir(), "certs", "norca-ca-next.pem"), CAKey: filepath.Join(plan.BaseDir(), "certs", "norca-ca-next-key.pem")}
	if key := readFile(t, copies.CAKey); !strings.HasPrefix(key, crypto.EncryptedPrefix) {
		t.Error("the copy of the key is in plain text")
	}
	// Nobody is told to move the files of a rotation that runs.
	if _, err := rotateCA(plan, vault, copies, time.Now()); err == nil || !strings.Contains(err.Error(), "begun already") {
		t.Errorf("a second rotation with the copies: %v", err)
	}
	f := newCARotationFiles(plan, state.New(plan, vault), false)
	for _, to := range []caStep{caTrust, caIssue} {
		if err := f.advance(rot, to); err != nil {
			t.Fatal(err)
		}
		unchanged()
	}
	if err := f.advance(rot, caDrop); err == nil || !strings.Contains(err.Error(), "ca_cert_path") {
		t.Errorf("drop: %v", err)
	}
	plan.Security.PKI.CACertPath, plan.Security.PKI.CAKeyPath = nextCACert, nextCAKey
	if err := newCARotationFiles(plan, state.New(plan, vault), false).advance(rot, caDrop); err != nil {
		t.Fatal(err)
	}
	unchanged()
	entries, err := os.ReadDir(filepath.Join(plan.BaseDir(), "certs"))
	if err != nil || len(entries) != 2 { // the state and the lock
		t.Errorf("certs has %v, %v", entries, err)
	}
}

// testCA is a CA with changes that pki.NewCA cannot make.
func testCA(t *testing.T, change func(*x509.Certificate)) (certPEM, keyPEM string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return testCAOf(t, key, change)
}

func testCAOf(t *testing.T, key *ecdsa.PrivateKey, change func(*x509.Certificate)) (certPEM, keyPEM string) {
	t.Helper()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(5, 0, 0),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	change(template)
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
}

// A rotation that could not end well does not begin, and changes no file.
func TestRotateCA_Refuses(t *testing.T) {
	type rotateCase struct {
		plan  *config.DeploymentPlan
		vault *crypto.Vault
		o     RotateCAOptions
	}
	put := func(t *testing.T, c *rotateCase, name, content string) {
		t.Helper()
		writeFiles(t, c.plan.BaseDir(), map[string]string{name: content})
	}
	// next puts another next CA into the files that the options name.
	next := func(change func(*x509.Certificate)) func(*testing.T, *rotateCase) {
		return func(t *testing.T, c *rotateCase) {
			t.Helper()
			cert, key := testCA(t, change)
			put(t, c, nextCACert, cert)
			put(t, c, nextCAKey, key)
		}
	}
	// nameNext gives the files of the next CA other names.
	nameNext := func(t *testing.T, c *rotateCase, cert, key string) {
		t.Helper()
		put(t, c, cert, readFile(t, c.o.CACert))
		put(t, c, key, readFile(t, c.o.CAKey))
		c.o.CACert, c.o.CAKey = filepath.Join(c.plan.BaseDir(), cert), filepath.Join(c.plan.BaseDir(), key)
	}
	for _, tt := range []struct {
		name       string
		configured bool
		set        func(t *testing.T, c *rotateCase)
		want       []string
	}{
		{"no TLS", false, func(_ *testing.T, c *rotateCase) { c.plan.Security.TLSEnabled = false }, []string{"security.tls_enabled"}},
		{"no CA yet", false, func(t *testing.T, c *rotateCase) {
			if err := os.RemoveAll(filepath.Join(c.plan.BaseDir(), "certs")); err != nil {
				t.Fatal(err)
			}
		}, []string{"norca-ca.pem", "does not exist", "apply"}},
		{"the old CA is no certificate", false, func(t *testing.T, c *rotateCase) { put(t, c, "certs/norca-ca.pem", "nothing") },
			[]string{"norca-ca.pem", "no certificate"}},
		{"two CAs in the file", true, func(t *testing.T, c *rotateCase) {
			put(t, c, ownCACert, readFile(t, filepath.Join(c.plan.BaseDir(), ownCACert))+readFile(t, c.o.CACert))
		}, []string{"ca.pem", "2 certificates", "keep only the one that signs", "\"own/ca.pem Root CA\"", "apply", "begin again"}},
		{"a key in the file of the old CA", true, func(t *testing.T, c *rotateCase) {
			put(t, c, ownCACert, readFile(t, filepath.Join(c.plan.BaseDir(), ownCACert))+readFile(t, filepath.Join(c.plan.BaseDir(), ownCAKey)))
		}, []string{"ca.pem", "private key"}},
		{"the key is missing", false, func(t *testing.T, c *rotateCase) {
			if err := os.Remove(caKeyFile(c.plan)); err != nil {
				t.Fatal(err)
			}
		}, []string{"norca-ca-key.pem", "--lost-key"}},
		{"the key of another CA", false, func(t *testing.T, c *rotateCase) {
			_, key := testCA(t, func(*x509.Certificate) {})
			put(t, c, "certs/norca-ca-key.pem", key)
		}, []string{"norca-ca-key.pem", "does not belong"}},
		{"the key is not lost", false, func(_ *testing.T, c *rotateCase) { c.o.LostKey = true }, []string{"norca-ca-key.pem", "--lost-key", "not lost", "run `norca-deployer pki rotate-ca`"}},
		{"the master key is missing", false, func(_ *testing.T, c *rotateCase) { c.vault = nil }, []string{"norca-ca-key.pem", "master key"}},
		{"the master key is missing, and the key is said to be lost", false, func(_ *testing.T, c *rotateCase) { c.vault, c.o.LostKey = nil, true },
			[]string{"norca-ca-key.pem", "master key"}},
		{"the old CA has ended", true, func(t *testing.T, c *rotateCase) {
			cert, key := testCA(t, func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Minute) })
			put(t, c, ownCACert, cert)
			put(t, c, ownCAKey, key)
		}, []string{"ca.pem", "ended on"}},
		{"the old CA is distrusted", false, func(_ *testing.T, c *rotateCase) {
			c.plan.Security.PKI.DistrustedCAFiles = []string{"certs/norca-ca.pem"}
		}, []string{"distrusted_ca_files", "the old CA"}},
		{"the next CA is distrusted", true, func(_ *testing.T, c *rotateCase) {
			c.plan.Security.PKI.DistrustedCAFiles = []string{nextCACert}
		}, []string{"distrusted_ca_files", "the next CA"}},
		{"a file of distrusted CAs is missing", false, func(_ *testing.T, c *rotateCase) {
			c.plan.Security.PKI.DistrustedCAFiles = []string{"none.pem"}
		}, []string{"distrusted_ca_files", "none.pem"}},
		{"files of a next CA that the deployer makes", false, func(_ *testing.T, c *rotateCase) { c.o.CACert, c.o.CAKey = "a.pem", "b.pem" },
			[]string{"--ca-cert", "security.pki.ca_cert_path"}},
		{"no next CA for a configured one", true, func(_ *testing.T, c *rotateCase) { c.o = RotateCAOptions{} }, []string{"--ca-cert", "--ca-key"}},
		{"no key", true, func(_ *testing.T, c *rotateCase) { c.o.CAKey = "" }, []string{"--ca-cert", "--ca-key"}},
		{"no certificate", true, func(_ *testing.T, c *rotateCase) { c.o.CACert = "" }, []string{"--ca-cert", "--ca-key"}},
		{"the file of the certificate is missing", true, func(_ *testing.T, c *rotateCase) { c.o.CACert = "none.pem" }, []string{"--ca-cert", "none.pem"}},
		{"the file of the key is missing", true, func(_ *testing.T, c *rotateCase) { c.o.CAKey = "none.pem" }, []string{"--ca-key", "none.pem"}},
		{"the key of another next CA", true, func(t *testing.T, c *rotateCase) {
			c.o.CAKey = filepath.Join(c.plan.BaseDir(), ownCAKey)
		}, []string{"--ca-key", "does not belong"}},
		{"the old CA again", true, func(_ *testing.T, c *rotateCase) {
			c.o.CACert, c.o.CAKey = filepath.Join(c.plan.BaseDir(), ownCACert), filepath.Join(c.plan.BaseDir(), ownCAKey)
		}, []string{"--ca-cert", "the CA of today"}},
		{"another certificate for the old key", true, func(t *testing.T, c *rotateCase) {
			ca, err := pki.LoadCA(filepath.Join(c.plan.BaseDir(), ownCACert), filepath.Join(c.plan.BaseDir(), ownCAKey))
			if err != nil {
				t.Fatal(err)
			}
			cert, key := testCAOf(t, ca.PrivateKey, func(*x509.Certificate) {})
			put(t, c, nextCACert, cert)
			put(t, c, nextCAKey, key)
		}, []string{"--ca-cert", "the key of the CA of today"}},
		{"two next CAs", true, func(t *testing.T, c *rotateCase) {
			other, _ := testCA(t, func(*x509.Certificate) {})
			put(t, c, nextCACert, readFile(t, c.o.CACert)+other)
		}, []string{"--ca-cert", "2 certificates", "keep only the one", "--ca-key", "begin again"}},
		{"a key in the file of the next CA", true, func(t *testing.T, c *rotateCase) {
			put(t, c, nextCACert, readFile(t, c.o.CACert)+readFile(t, c.o.CAKey))
		}, []string{"--ca-cert", "private key"}},
		{"no CA", true, next(func(c *x509.Certificate) { c.IsCA = false }), []string{"--ca-cert", "no CA"}},
		{"a CA that signs no certificate", true, next(func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageCRLSign }), []string{"--ca-cert", "no CA"}},
		{"a next CA that has ended", true, next(func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Minute) }), []string{"--ca-cert", "ended on"}},
		{"a next CA that ends soon", true, next(func(c *x509.Certificate) { c.NotAfter = time.Now().Add(30*24*time.Hour - time.Minute) }),
			[]string{"--ca-cert", "in 29 days", "30 days"}},
		{"a next CA of the future", true, next(func(c *x509.Certificate) { c.NotBefore = time.Now().Add(time.Hour) }), []string{"--ca-cert", "not valid yet"}},
		{"a next CA for other names", true, next(func(c *x509.Certificate) {
			c.PermittedDNSDomains, c.PermittedDNSDomainsCritical = []string{"example.org"}, true
		}), []string{"--ca-cert", "does not trust"}},
		{"a next CA for other URIs", true, next(func(c *x509.Certificate) {
			c.PermittedURIDomains, c.PermittedDNSDomainsCritical = []string{"example.org"}, true
		}), []string{"--ca-cert", "does not trust"}},
		{"a next CA for other addresses", true, next(func(c *x509.Certificate) {
			c.ExcludedIPRanges = []*net.IPNet{{IP: net.IPv4(10, 0, 0, 0).To4(), Mask: net.CIDRMask(24, 32)}}
			c.PermittedDNSDomainsCritical = true
		}), []string{"--ca-cert", "does not trust"}},
		{"a next CA without a node CA below it", true, func(t *testing.T, c *rotateCase) {
			next(func(c *x509.Certificate) { c.MaxPathLenZero = true })(t, c)
			c.plan.NodeScaling = &config.NodeScalingConfig{Enabled: true}
		}, []string{"--ca-cert", "node CA"}},
		{"the names of the copies", true, func(t *testing.T, c *rotateCase) {
			nameNext(t, c, "certs/norca-ca-next.pem", "certs/norca-ca-next-key.pem")
		}, []string{"--ca-cert", "norca-ca-next.pem", "another name"}},
		{"the name of the copy of the key", true, func(t *testing.T, c *rotateCase) {
			nameNext(t, c, "certs/mine.pem", "certs/norca-ca-next-key.pem")
		}, []string{"--ca-key", "norca-ca-next-key.pem", "another name"}},
		{"the name of the first copy of the key", true, func(t *testing.T, c *rotateCase) {
			cert := pemCertificates([]byte(readFile(t, c.o.CACert)))[0]
			nameNext(t, c, "certs/mine.pem", "certs/norca-ca-new-"+fingerprint(cert)[:16]+"-key.pem")
		}, []string{"--ca-key", "norca-ca-new-", "another name"}},
		{"content for a path", true, func(t *testing.T, c *rotateCase) { c.o.CAKey = readFile(t, c.o.CAKey) }, []string{"--ca-key", "not its content"}},
		{"nobody was asked", false, func(_ *testing.T, c *rotateCase) { c.o.Immediately = true }, []string{"nothing was changed", "--yes"}},
		{"nobody was asked, and the key is missing", false, func(t *testing.T, c *rotateCase) {
			c.o.Immediately = true
			if err := os.Remove(caKeyFile(c.plan)); err != nil {
				t.Fatal(err)
			}
		}, []string{"norca-ca-key.pem", "--lost-key"}},
		{"cancel with others", false, func(_ *testing.T, c *rotateCase) { c.o.Cancel, c.o.LostKey = true, true }, []string{"--cancel"}},
		{"the step of the nodes with others", false, func(_ *testing.T, c *rotateCase) { c.o.FromNodes, c.o.Immediately = true, true }, []string{"--step-from-nodes"}},
		{"cancel and the step of the nodes", false, func(_ *testing.T, c *rotateCase) { c.o.FromNodes, c.o.Cancel = true, true }, []string{"do not go together"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &rotateCase{vault: testVault(t)}
			if tt.configured {
				c.plan, c.o = configuredCA(t, spiffePlan)
			} else {
				c.plan = managedCA(t, spiffePlan, c.vault)
			}
			tt.set(t, c)
			if unlock, err := newCARotationFiles(c.plan, nil, false).lock(); err == nil { // the empty file stays
				unlock()
			}
			before := dirTree(t, c.plan.BaseDir())
			_, err := rotateCA(c.plan, c.vault, c.o, time.Now())
			if err == nil {
				t.Fatal("accepted")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("%v\nwants %q", err, w)
				}
			}
			if strings.Contains(err.Error(), "PRIVATE KEY-----") {
				t.Errorf("the error shows a key: %v", err)
			}
			sameTree(t, before, dirTree(t, c.plan.BaseDir()))
		})
	}
}

// A CA of a user can have other limits and texts than one of the deployer.
func TestRotateCA_AcceptsTheUsersCA(t *testing.T) {
	plan, o := configuredCA(t, spiffePlan)
	cert, key := testCA(t, func(c *x509.Certificate) { c.MaxPathLenZero, c.KeyUsage = true, 0 })
	writeFiles(t, plan.BaseDir(), map[string]string{nextCACert: "Subject: CN = test\n" + cert, nextCAKey: key})
	if _, err := rotateCA(plan, nil, o, time.Now()); err != nil {
		t.Fatal(err)
	}
	if rot := readRotation(t, plan, nil); !strings.HasPrefix(string(rot.NextPEM), "Subject: ") {
		t.Error("the file was not kept as it is")
	}
}

// A next CA that lives short is taken with a warning.
func TestRotateCA_WarnsAboutTheNextCA(t *testing.T) {
	const day = 24 * time.Hour
	now := time.Now()
	for _, tt := range []struct {
		name      string
		old, next time.Duration
		want      []string // none: no warning
	}{
		{"it lives longer", 1000 * day, 1001 * day, nil},
		{"it ends with the old one", 1000 * day, 1000 * day, nil},
		{"it ends before the old one", 1001 * day, 1000 * day, []string{now.Add(1000 * day).UTC().Format(time.DateOnly), now.Add(1001 * day).UTC().Format(time.DateOnly)}},
		{"it ends in half a year", 170 * day, 179 * day, []string{now.Add(179 * day).UTC().Format(time.DateOnly), "in 178 days"}},
		{"it is good for a month", 170 * day, 30*day + time.Hour, []string{"in 30 days"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plan, o := configuredCA(t, spiffePlan)
			for name, left := range map[string]time.Duration{ownCACert: tt.old, nextCACert: tt.next} {
				cert, key := testCA(t, func(c *x509.Certificate) { c.NotAfter = now.Add(left) })
				keyName := map[string]string{ownCACert: ownCAKey, nextCACert: nextCAKey}[name]
				writeFiles(t, plan.BaseDir(), map[string]string{name: cert, keyName: key})
			}
			res, err := rotateCA(plan, nil, o, now)
			if err != nil {
				t.Fatal(err)
			}
			if (len(res.Warnings) == 1) != (tt.want != nil) || len(res.Warnings) > 1 {
				t.Fatalf("warnings %q", res.Warnings)
			}
			for _, w := range tt.want {
				if !strings.Contains(res.Warnings[0], w) {
					t.Errorf("%s\nwants %q", res.Warnings[0], w)
				}
			}
		})
	}
}

// The steps of a rotation wait for machines that the deployer does not see. The CA of today must
// live that long, or the rotation is to wait for none. The text has the way to that.
func TestRotateCA_WarnsAboutTheOldCA(t *testing.T) {
	const day = 24 * time.Hour
	now := time.Now()
	for _, tt := range []struct {
		left        time.Duration
		immediately bool
		want        string // in the warning, "" for none
	}{
		{60*day + time.Minute, false, ""},
		{60*day - time.Minute, false, "in 59 days"},
		{time.Hour, false, "in 0 days"},
		{time.Hour, true, ""},
	} {
		plan, o := configuredCA(t, spiffePlan)
		cert, key := testCA(t, func(c *x509.Certificate) { c.NotAfter = now.Add(tt.left) })
		writeFiles(t, plan.BaseDir(), map[string]string{ownCACert: cert, ownCAKey: key})
		o.Immediately, o.Yes = tt.immediately, tt.immediately
		res, err := rotateCA(plan, nil, o, now)
		if err != nil {
			t.Fatal(err)
		}
		if (len(res.Warnings) == 1) != (tt.want != "") || len(res.Warnings) > 1 {
			t.Fatalf("%s left, immediately %t: warnings %q", tt.left, tt.immediately, res.Warnings)
		}
		if tt.want == "" {
			continue
		}
		for _, w := range []string{tt.want, now.Add(tt.left).UTC().Format(time.DateOnly), "rotate-ca --immediately"} {
			if !strings.Contains(res.Warnings[0], w) {
				t.Errorf("%s\nwants %q", res.Warnings[0], w)
			}
		}
	}
}

// Without its key the old CA can still be replaced.
func TestRotateCA_LostKey(t *testing.T) {
	for name, lose := range map[string]func(path string) (*crypto.Vault, error){
		"missing":            func(path string) (*crypto.Vault, error) { return testVault(t), os.Remove(path) },
		"broken":             func(path string) (*crypto.Vault, error) { return nil, os.WriteFile(path, []byte("lost"), 0o600) },
		"another master key": func(string) (*crypto.Vault, error) { return testVault(t), nil },
	} {
		t.Run(name, func(t *testing.T) {
			plan := managedCA(t, spiffePlan, testVault(t))
			vault, err := lose(caKeyFile(plan))
			if err != nil {
				t.Fatal(err)
			}
			res, err := rotateCA(plan, vault, RotateCAOptions{LostKey: true}, time.Now())
			if err != nil || !res.LostKey {
				t.Fatalf("%+v, %v", res, err)
			}
			rot := readRotation(t, plan, vault)
			set, err := newCARotationFiles(plan, state.OpenReadOnly(plan, vault), true).set(rot, true)
			if err != nil || !rot.LostKey || !set.NoKey || set.Signer.PrivateKey != nil {
				t.Errorf("%+v, %v", set, err)
			}
		})
	}
}

// The machines of node scaling have a certificate of an intermediate CA. The next CA is tried
// with one too.
func TestRotateCA_NodeScaling(t *testing.T) {
	plan := managedCA(t, spiffePlan, nil)
	plan.NodeScaling = &config.NodeScalingConfig{Enabled: true}
	if _, err := rotateCA(plan, nil, RotateCAOptions{}, time.Now()); err != nil {
		t.Error(err)
	}
}

func TestRotateCA_Immediately(t *testing.T) {
	plan := managedCA(t, spiffePlan, nil)
	res, err := rotateCA(plan, nil, RotateCAOptions{Immediately: true, Yes: true}, time.Now())
	if err != nil || !res.Immediately || !readRotation(t, plan, nil).Immediately {
		t.Errorf("%+v, %v", res, err)
	}
}

// The rotation is about every region that uses the CA of the directory.
func TestRotateCA_Regions(t *testing.T) {
	vault := testVault(t)
	plan := managedCA(t, spiffePlan, vault)
	store := state.New(plan, vault)
	for _, region := range []string{"us", "ap"} {
		inst, err := store.LoadInstalled(region)
		if err != nil {
			t.Fatal(err)
		}
		if region == "us" {
			inst.Nodes["n1"] = &state.InstalledNode{}
		}
		if err := store.SaveInstalled(inst); err != nil {
			t.Fatal(err)
		}
	}
	writeFiles(t, plan.BaseDir(), map[string]string{".norca-deployer/other.json": "{}"})
	res, err := rotateCA(plan, vault, RotateCAOptions{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"eu", "us"} // ap has no node
	if !slices.Equal(res.Regions, want) || len(res.Waits) > 0 {
		t.Errorf("regions %q, waits for %q", res.Regions, res.Waits)
	}
	if _, err := rotateOrCancel(plan, vault, true); err != nil {
		t.Fatal(err)
	}
	// A list that nobody can read can be one of a region with nodes.
	writeFiles(t, plan.BaseDir(), map[string]string{".norca-deployer/nodes-us.json": "{"})
	if _, err := rotateCA(plan, vault, RotateCAOptions{}, time.Now()); err == nil || !strings.Contains(err.Error(), "nodes-us.json") {
		t.Errorf("a broken list: %v", err)
	}
}

// Where the disk does not tell "EU" from "eu", the list of nodes-EU.json is the one of the region
// eu of the plan. As two regions, one of them could never finish.
func TestRotateCA_RegionInOtherLetters(t *testing.T) {
	plan := managedCA(t, spiffePlan, nil)
	store := state.New(plan, nil)
	for _, region := range []string{"EU", "US"} {
		inst, err := store.LoadInstalled(region)
		if err != nil {
			t.Fatal(err)
		}
		inst.Nodes["n1"] = &state.InstalledNode{}
		if err := store.SaveInstalled(inst); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"EU", "US", "eu"}
	if _, err := os.Stat(store.Path("nodes-eu.json")); err == nil {
		want = []string{"US", "eu"}
	}
	res, err := rotateCA(plan, nil, RotateCAOptions{}, time.Now())
	if err != nil || !slices.Equal(res.Regions, want) {
		t.Errorf("got %+v, %v, want %q", res, err, want)
	}
}

func TestRotateCA_Cancel(t *testing.T) {
	for _, tt := range []struct {
		step caStep
		want []string // in the error, none when it is accepted
	}{
		{caPrepared, nil},
		{caTrust, nil},
		{caIssue, []string{"issue", "cannot be cancelled"}},
		{caDrop, []string{"drop", "cannot be cancelled"}},
		{caCancel, []string{"given up already", "apply"}},
	} {
		for _, noKey := range []bool{false, true} {
			c := newRotationCase(t, nil, false).at(t, tt.step)
			if noKey { // a cancel needs no key of the next CA
				if err := os.Remove(c.path("certs/norca-ca-next-key.pem")); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			}
			res, err := rotateOrCancel(c.plan, nil, true)
			if tt.want == nil {
				if err != nil {
					t.Errorf("%s: %v", tt.step, err)
					continue
				}
				rot := readRotation(t, c.plan, nil)
				if ended := tt.step == caPrepared; res.Ended != ended || (rot == nil) != ended || !ended && rot.Step != caCancel {
					t.Errorf("%s: %+v, %+v", tt.step, res, rot)
				}
				continue
			}
			for _, w := range tt.want {
				if err == nil || !strings.Contains(err.Error(), w) {
					t.Errorf("%s: %v\nwants %q", tt.step, err, w)
				}
			}
			if rot := readRotation(t, c.plan, nil); rot == nil || rot.Step != tt.step {
				t.Errorf("%s: the step is another one now", tt.step)
			}
		}
	}
}

// What stops a rotation is in its report: a key that is missing, and a plan with another CA.
func TestShowCARotation_Warns(t *testing.T) {
	const nextKey, key = "certs/norca-ca-next-key.pem", "certs/norca-ca-key.pem"
	for _, tt := range []struct {
		name       string
		configured bool
		step       caStep
		gone       string // the file that is missing
		want       []string
	}{
		{"prepared", false, caPrepared, nextKey, []string{nextKey, "backup", "--cancel"}},
		{"trust", true, caTrust, nextKey, []string{nextKey, "backup", "--cancel"}},
		{"issue", false, caIssue, nextKey, []string{nextKey, "backup"}},
		{"issue without the old key", false, caIssue, key, nil},
		{"drop", false, caDrop, key, []string{key, "backup"}},
		{"drop with a CA of the user", true, caDrop, nextCAKey, []string{nextCAKey, "backup"}},
		{"cancel", false, caCancel, nextKey, nil},
	} {
		c := newRotationCase(t, nil, tt.configured).at(t, tt.step)
		show := func() *CARotationReport {
			t.Helper()
			res, err := ShowCARotation(c.plan, nil)
			if err != nil {
				t.Fatalf("%s: %v", tt.name, err)
			}
			return res
		}
		if w := show().Warnings; w != nil {
			t.Errorf("%s: warnings without a reason: %q", tt.name, w)
		}
		if err := os.Remove(c.path(tt.gone)); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		warnings := show().Warnings
		if len(warnings) != min(len(tt.want), 1) {
			t.Fatalf("%s: got %q", tt.name, warnings)
		}
		for _, w := range tt.want {
			if !strings.Contains(warnings[0], filepath.FromSlash(w)) {
				t.Errorf("%s: %s\nwants %q", tt.name, warnings[0], w)
			}
		}
		if len(tt.want) > 0 && slices.Contains(tt.want, "--cancel") != strings.Contains(warnings[0], "--cancel") {
			t.Errorf("%s: a cancel is possible or not: %s", tt.name, warnings[0])
		}
	}

	c := newRotationCase(t, nil, false).at(t, caPrepared)
	newKey := c.files().newKey(c.rot)
	if err := os.Rename(c.path(nextKey), newKey); err != nil {
		t.Fatal(err)
	}
	res, err := ShowCARotation(c.plan, nil)
	if err != nil || res.Warnings != nil || !slices.Contains(res.Files, newKey) || !res.PlainKey {
		t.Errorf("a key that the next run moves: %+v, %v", res, err)
	}
	c = newRotationCase(t, nil, false).at(t, caDrop)
	if err := os.Rename(c.path(key), c.path(nextKey)); err != nil { // the step stopped before this move
		t.Fatal(err)
	}
	if res, err := ShowCARotation(c.plan, nil); err != nil || res.Warnings != nil {
		t.Errorf("a key that the next run moves to the CA: %+v, %v", res, err)
	}

	for _, step := range []caStep{caPrepared, caDrop} {
		c = newRotationCase(t, nil, true).at(t, step)
		other, _ := testCA(t, func(*x509.Certificate) {})
		writeFiles(t, c.plan.BaseDir(), map[string]string{"own/other.pem": other}) // its key is of no interest here
		c.nameCA("own/other.pem", "own/other-key.pem")
		res, err = ShowCARotation(c.plan, nil)
		if err != nil || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "another CA") || !strings.Contains(res.Warnings[0], c.path("own/other.pem")) {
			t.Errorf("a plan with another CA: %+v, %v", res, err)
		}
	}
}

// A cancel can stop after the state was written, when another program has a file open. The second
// one ends the rotation and says so, and a new rotation can begin at once too.
func TestRotateCA_AfterACancelThatStopped(t *testing.T) {
	for writes := 1; ; writes++ {
		for _, cancel := range []bool{true, false} {
			c := newRotationCase(t, nil, false).at(t, caPrepared)
			f := c.files()
			f.disk = &stoppingDisk{f.disk, writes}
			if err := f.cancel(c.rot, false); err == nil {
				if writes < 3 {
					t.Fatalf("a cancel has only %d changes", writes)
				}
				return
			}
			if cancel { // an apply ends it too, and has no rotation then
				other := newRotationCase(t, nil, false).at(t, caPrepared)
				f := other.files()
				f.disk = &stoppingDisk{f.disk, writes}
				if err := f.cancel(other.rot, false); err == nil {
					t.Fatal("the cancel did not stop")
				}
				if rot, err := other.files().read(); rot != nil || err != nil {
					t.Errorf("after %d changes: an apply reads %+v, %v", writes, rot, err)
				}
			}
			res, err := rotateOrCancel(c.plan, nil, cancel)
			if err != nil {
				t.Errorf("after %d changes, cancel %t: %v", writes, cancel, err)
				continue
			}
			if ended := readRotation(t, c.plan, nil) == nil; ended != cancel || res.Ended != cancel {
				t.Errorf("after %d changes, cancel %t: %+v", writes, cancel, res)
			}
			if same := res.Next == caInfo(c.next.Certificate); same != cancel || (len(res.Files) == 0) != cancel {
				t.Errorf("after %d changes, cancel %t: it names %+v and %q", writes, cancel, res.Next, res.Files)
			}
		}
	}
}

// While another run has the lock, the command changes nothing.
func TestRotateCA_Locked(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caPrepared)
	unlock, err := c.files().lock()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	before := dirTree(t, c.plan.BaseDir())
	for _, cancel := range []bool{false, true} {
		if _, err := rotateOrCancel(c.plan, nil, cancel); !errors.Is(err, errFileLocked) {
			t.Errorf("cancel %t: %v", cancel, err)
		}
	}
	if res, err := ShowCARotation(c.plan, nil); err != nil || res.Step != "prepared" {
		t.Errorf("show: %+v, %v", res, err)
	}
	sameTree(t, before, dirTree(t, c.plan.BaseDir()))
}

// Of runs at the same time one prepares the rotation. The others find the lock or its state.
func TestRotateCA_AtTheSameTime(t *testing.T) {
	plan := managedCA(t, spiffePlan, nil)
	type result struct {
		res *CARotationReport
		err error
	}
	results := make(chan result)
	const runs = 8
	for range runs {
		go func() {
			res, err := rotateCA(plan, nil, RotateCAOptions{}, time.Now())
			results <- result{res, err}
		}()
	}
	var done []CAInfo
	for range runs {
		switch r := <-results; {
		case r.err == nil:
			done = append(done, r.res.Next)
		case !errors.Is(r.err, errFileLocked) && !strings.Contains(r.err.Error(), "begun already"):
			t.Error(r.err)
		}
	}
	if show, err := ShowCARotation(plan, nil); err != nil || len(done) != 1 || show.Next != done[0] {
		t.Errorf("%d rotations were prepared, %+v, %v", len(done), show, err)
	}
}

// A plan with a CA of its own has no part in the rotation of the directory.
func TestRotateCA_AnotherCA(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caPrepared)
	writeFiles(t, c.plan.BaseDir(), map[string]string{ownCACert: string(c.next.CertPEM)})
	other, key := testCA(t, func(*x509.Certificate) {})
	writeFiles(t, c.plan.BaseDir(), map[string]string{ownCACert: other, ownCAKey: key})
	c.nameCA(ownCACert, ownCAKey)
	for _, cancel := range []bool{false, true} {
		if _, err := rotateOrCancel(c.plan, nil, cancel); err == nil || !strings.Contains(err.Error(), "another CA") {
			t.Errorf("cancel %t: %v", cancel, err)
		}
	}
	if readRotation(t, c.plan, nil).Step != caPrepared {
		t.Error("the rotation was changed")
	}
	if _, err := ShowCARotation(c.plan, nil); err != nil {
		t.Error(err)
	}
}

// rotateCA is the command for a cluster that does not answer. Yes answers its question.
func rotateCA(plan *config.DeploymentPlan, vault *crypto.Vault, o RotateCAOptions, now time.Time) (*CARotationReport, error) {
	r := NewRunner(plan, vault)
	r.connect = func(*config.NodeConfig) (connector.Connector, error) { return nil, errors.New("no route to host") }
	return r.RotateCA(context.Background(), o, now, func([]string, string) bool { return o.Yes })
}
