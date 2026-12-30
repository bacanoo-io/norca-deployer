// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

const nodeCAFile = "/etc/norca.d/tls/ca.pem"

var allCASteps = []caStep{caPrepared, caTrust, caIssue, caDrop, caCancel}

// loaded is a runner that read the CA of the case, as an apply does it.
func (c *rotationCase) loaded(t *testing.T) *Runner {
	t.Helper()
	r := storeRunner(c.plan, c.vault)
	r.Out = io.Discard
	if err := r.loadPKI(); err != nil {
		t.Fatal(err)
	}
	return r
}

// nodes are the targets of the plan, with an empty disk.
func (c *rotationCase) nodes() []*target {
	var res []*target
	add := func(n *config.NodeConfig, isMaster bool) {
		res = append(res, &target{node: n, isMaster: isMaster, paths: storage.ResolveNodePaths(n, c.plan), conn: connector.NewFakeConnector()})
	}
	add(&c.plan.Inventory.Masters[0], true)
	add(&c.plan.Inventory.Clients[0], false)
	return res
}

func diskOf(t *target) map[string][]byte { return t.conn.(*connector.FakeConnector).Files }

// A run loads what the step of the rotation gives the nodes.
func TestLoadPKI_Rotation(t *testing.T) {
	trusted := map[caStep]string{caPrepared: "old", caTrust: "old next", caIssue: "next old", caDrop: "next", caCancel: "old"}
	for _, configured := range []bool{false, true} {
		for _, step := range allCASteps {
			t.Run(fmt.Sprintf("%s, configured %t", step, configured), func(t *testing.T) {
				c := newRotationCase(t, testVault(t), configured).at(t, step)
				signer := c.old
				if step == caIssue || step == caDrop {
					signer = c.next
				}
				r := c.loaded(t)
				if !r.ca.Certificate.Equal(signer.Certificate) || r.ca.PrivateKey == nil || r.newCA || c.names(r.trustedCAs()) != trusted[step] {
					t.Errorf("signed by %s, trusted %q", r.ca.Certificate.Subject, c.names(r.trustedCAs()))
				}
				// A run that only reads opens no key and changes no file.
				before := dirTree(t, c.plan.BaseDir())
				r = NewRunner(c.plan, nil)
				if err := r.openReadOnly(t.Context()); err != nil {
					t.Fatal(err)
				}
				defer r.closeReadOnly()
				if err := r.loadPKI(); err != nil {
					t.Fatal(err)
				}
				if !r.ca.Certificate.Equal(signer.Certificate) || r.ca.PrivateKey != nil || r.reading.noCAKey || c.names(r.trustedCAs()) != trusted[step] {
					t.Errorf("plan: signed by %s, trusted %q, no key %t", r.ca.Certificate.Subject, c.names(r.trustedCAs()), r.reading.noCAKey)
				}
				sameTree(t, before, dirTree(t, c.plan.BaseDir()))
			})
		}
	}
}

func TestLoadPKI_RotationWithoutTheOldKey(t *testing.T) {
	c := newRotationCase(t, testVault(t), false)
	c.rot.LostKey = true
	if err := os.Remove(caKeyFile(c.plan)); err != nil {
		t.Fatal(err)
	}
	c.at(t, caTrust)
	r := storeRunner(c.plan, c.vault)
	var out strings.Builder
	r.Out = &out
	if err := r.loadPKI(); err != nil || r.ca.PrivateKey != nil {
		t.Fatalf("%v, %+v", err, r.ca)
	}
	if !strings.Contains(out.String(), "The key of the CA is missing ("+caKeyFile(c.plan)) {
		t.Errorf("no warning:\n%s", out.String())
	}
	// A server that needs a certificate cannot get one. The message names the files of the signer.
	err := r.checkCAKey(c.nodes())
	for _, want := range []string{"10.0.0.1", c.path("certs/norca-ca.pem"), c.path("certs/norca-ca-key.pem"), "take a new node out of the plan", `the step "issue"`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v\nwants %q", err, want)
		}
	}
	if err := c.files().advance(c.rot, caIssue); err != nil {
		t.Fatal(err)
	}
	if err := c.loaded(t).checkCAKey(c.nodes()); err != nil {
		t.Errorf("issue: %v", err)
	}
}

// The checks of the CA are about the one that signs at the step.
func TestLoadPKI_RotationWarnsAboutTheCA(t *testing.T) {
	c := newRotationCase(t, nil, true)
	cert, key := testCA(t, func(cert *x509.Certificate) {
		cert.NotAfter = time.Now().Add(100*24*time.Hour + time.Hour)
		cert.URIs = []*url.URL{{Scheme: "spiffe", Host: "other.example"}}
	})
	old, err := pki.ParseCA([]byte(cert), []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	c.old, c.rot = old, newCARotation(old, c.next, time.Now())
	c.rot.Configured = true
	writeFiles(t, c.plan.BaseDir(), map[string]string{ownCACert: cert, ownCAKey: key})
	c.at(t, caPrepared)
	for _, step := range []caStep{caPrepared, caTrust, caIssue} {
		if step != caPrepared {
			if err := c.files().advance(c.rot, step); err != nil {
				t.Fatal(err)
			}
		}
		r := storeRunner(c.plan, nil)
		var out strings.Builder
		r.Out = &out
		if err := r.loadPKI(); err != nil {
			t.Fatal(err)
		}
		for _, w := range []string{"[WARN] The CA expires on " + old.Certificate.NotAfter.Format(time.DateOnly) + " (in 100 days)", "[WARN] The CA carries spiffe://other.example"} {
			if strings.Contains(out.String(), w) != (step != caIssue) {
				t.Errorf("%s: the output is\n%s\nabout %q", step, out.String(), w)
			}
		}
		if got := out.String(); strings.Contains(got, "rotate-ca") || strings.Contains(got, "finish the rotation") != (step != caIssue) {
			t.Errorf("%s: what to do is in\n%s", step, got)
		}
	}
}

// A next CA that ends soon needs another rotation after this one.
func TestLoadPKI_RotationToACAThatEndsSoon(t *testing.T) {
	c := newRotationCase(t, nil, true)
	cert, key := testCA(t, func(cert *x509.Certificate) { cert.NotAfter = time.Now().Add(100*24*time.Hour + time.Hour) })
	var err error
	if c.next, err = pki.ParseCA([]byte(cert), []byte(key)); err != nil {
		t.Fatal(err)
	}
	c.rot = newCARotation(c.old, c.next, time.Now())
	c.rot.Configured = true
	writeFiles(t, c.plan.BaseDir(), map[string]string{nextCACert: cert, nextCAKey: key})
	c.at(t, caIssue)
	r := storeRunner(c.plan, nil)
	var out strings.Builder
	r.Out = &out
	if err := r.loadPKI(); err != nil {
		t.Fatal(err)
	}
	if want := "(in 100 days), and the node certificates end with it: finish the rotation that runs, and begin another one before that day"; !strings.Contains(out.String(), want) {
		t.Errorf("the output is\n%s", out.String())
	}
}

// The message about a key that is missing names the files of the CA that signs at this step.
func TestCheckCAKey_NamesTheSigner(t *testing.T) {
	c := newRotationCase(t, nil, true).at(t, caIssue)
	if err := os.Remove(c.path("certs/norca-ca-next-key.pem")); err != nil {
		t.Fatal(err)
	}
	r := c.loaded(t)
	err := r.checkCAKey(c.nodes())
	if err == nil || !strings.Contains(err.Error(), "norca-ca-next-key.pem") || strings.Contains(err.Error(), filepath.FromSlash(ownCAKey)) {
		t.Errorf("got %v", err)
	}
	if _, err := r.issueLeaf(pki.ClientIdentity("eu"), "x"); err == nil || !strings.Contains(err.Error(), "norca-ca-next.pem") {
		t.Errorf("got %v", err)
	}
}

// Keys in plain text are encrypted when there is a master key, at each step and in each place.
func TestLoadPKI_RotationProtectsTheKeys(t *testing.T) {
	for _, configured := range []bool{false, true} {
		for _, step := range allCASteps {
			c := newRotationCase(t, nil, configured).at(t, step)
			own := onlyBelow(dirTree(t, c.plan.BaseDir()), c.path("own"))
			c.vault = testVault(t)
			c.loaded(t)
			c.settled(t, step, false) // finds a plain key too
			sameTree(t, own, onlyBelow(dirTree(t, c.plan.BaseDir()), c.path("own")))
		}
	}
}

// A plan can name the CA in certs/ too. Then its key is a file of the user, in whatever step.
func TestLoadPKI_RotationLeavesTheUsersKey(t *testing.T) {
	c := newRotationCase(t, nil, true)
	names := []string{"certs/norca-ca.pem", "certs/norca-ca-key.pem"}
	writeFiles(t, c.plan.BaseDir(), map[string]string{names[0]: string(c.old.CertPEM), names[1]: string(c.old.KeyPEM)})
	c.nameCA(names[0], names[1])
	before := dirTree(t, c.plan.BaseDir())
	c.vault = testVault(t)
	for i, step := range []caStep{caPrepared, caTrust, caIssue} {
		if i == 0 {
			c.at(t, step)
		} else if err := c.files().advance(c.rot, step); err != nil {
			t.Fatal(err)
		}
		c.loaded(t)
		after := dirTree(t, c.plan.BaseDir())
		for _, name := range names {
			if path := c.path(name); after[path] != before[path] {
				t.Errorf("%s: %s was changed", step, name)
			}
		}
	}
}

func TestLoadPKI_RotationRefuses(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caPrepared)
	c.plan.Security.PKI.DistrustedCAFiles = []string{"certs/norca-ca.pem"}
	if err := storeRunner(c.plan, nil).loadPKI(); err == nil || !strings.Contains(err.Error(), "distrusted_ca_files") {
		t.Errorf("the old CA is distrusted: %v", err)
	}
	// At the last step no node needs the old CA, and at a cancel none needs the next one.
	for step, file := range map[caStep]string{caDrop: "old.pem", caCancel: "next.pem"} {
		c := newRotationCase(t, nil, false).at(t, step)
		writeFiles(t, c.plan.BaseDir(), map[string]string{"old.pem": string(c.old.CertPEM), "next.pem": string(c.next.CertPEM)})
		c.plan.Security.PKI.DistrustedCAFiles = []string{file}
		if err := storeRunner(c.plan, nil).loadPKI(); err != nil {
			t.Errorf("%s with %s distrusted: %v", step, file, err)
		}
	}
}

// The nodes get the CAs of the step, and a new certificate only when another CA signs.
func TestProvisionCertificates_Rotation(t *testing.T) {
	for _, configured := range []bool{false, true} {
		t.Run(fmt.Sprintf("configured %t", configured), func(t *testing.T) {
			c := newRotationCase(t, testVault(t), configured)
			c.plan.Security.VerifyHTTPSClient = true // cli.pem
			nodes := c.nodes()
			provision := func(name string, wantCA string, wantChanged, wantNew bool) {
				t.Helper()
				r := c.loaded(t)
				for _, n := range nodes {
					certPath, _ := n.nodeCertPaths()
					before := string(diskOf(n)[certPath])
					changed, err := r.provisionCertificates(n)
					if err != nil {
						t.Fatalf("%s: %v", name, err)
					}
					if got := c.names(diskOf(n)[nodeCAFile]); got != wantCA || changed != wantChanged {
						t.Errorf("%s: %s has the CAs %q and changed %t, want %q and %t", name, n.node.Host, got, changed, wantCA, wantChanged)
					}
					if isNew := string(diskOf(n)[certPath]) != before; isNew != wantNew {
						t.Errorf("%s: %s has a new certificate: %t", name, n.node.Host, isNew)
					}
					leaf, err := parseCertificatePEM(diskOf(n)[certPath])
					if err != nil || leaf.CheckSignatureFrom(r.ca.Certificate) != nil {
						t.Errorf("%s: %s has a certificate of another CA (%v)", name, n.node.Host, err)
					}
				}
				if err := r.savePKI(); err != nil {
					t.Fatal(err)
				}
				cli, err := parseCertificatePEM([]byte(readFile(t, c.path("certs/cli.pem"))))
				if err != nil || cli.CheckSignatureFrom(r.ca.Certificate) != nil {
					t.Errorf("%s: cli.pem is of another CA (%v)", name, err)
				}
			}
			provision("before", "old", true, true)
			c.at(t, caPrepared)
			provision("prepared", "old", false, false)
			for _, tt := range []struct {
				step   caStep
				ca     string
				newOne bool
			}{{caTrust, "old next", false}, {caIssue, "next old", true}, {caDrop, "next", false}} {
				if tt.step == caDrop && configured {
					c.nameCA(nextCACert, nextCAKey)
				}
				if err := c.files().advance(c.rot, tt.step); err != nil {
					t.Fatal(err)
				}
				provision(string(tt.step), tt.ca, true, tt.newOne)
				provision(string(tt.step)+" again", tt.ca, false, false)
			}
			if err := c.files().end(c.rot); err != nil {
				t.Fatal(err)
			}
			provision("after it", "next", false, false)
		})
	}
	t.Run("cancel", func(t *testing.T) {
		c := newRotationCase(t, nil, false)
		n := c.nodes()[0]
		for _, step := range []caStep{"", caPrepared, caTrust, caCancel} {
			switch step {
			case "":
			case caPrepared:
				c.at(t, caPrepared)
			default:
				if err := c.files().advance(c.rot, step); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := c.loaded(t).provisionCertificates(n); err != nil {
				t.Fatal(err)
			}
		}
		if got := string(diskOf(n)[nodeCAFile]); got != string(c.old.CertPEM) {
			t.Errorf("the node has %q", c.names([]byte(got)))
		}
	})
}

// During a rotation a node has the CAs of its step or of the one before. An apply changes no
// node when another one has neither.
func TestCheckClusterCA_Rotation(t *testing.T) {
	other, err := pki.NewCA("other", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	fits := map[caStep][]string{
		caPrepared: {"old"}, caTrust: {"old", "old next"}, caIssue: {"old next", "next old"},
		caDrop: {"next old", "next"}, caCancel: {"old next", "old"},
	}
	behind := map[caStep][]string{caIssue: {"old"}, caDrop: {"old", "old next"}}
	for _, step := range allCASteps {
		c := newRotationCase(t, nil, false).at(t, step)
		pems := map[string][]byte{
			"old": c.old.CertPEM, "next": c.next.CertPEM, "old next": joinPEM(c.old.CertPEM, c.next.CertPEM),
			"next old": joinPEM(c.next.CertPEM, c.old.CertPEM), "other": other.CertPEM, "old other": joinPEM(c.old.CertPEM, other.CertPEM),
			"nothing": []byte("no certificate"),
		}
		r := c.loaded(t)
		for name, data := range pems {
			ts := c.nodes()
			diskOf(ts[1])[nodeCAFile] = data
			err := r.checkClusterCA(ts)
			if name == "nothing" || slices.Contains(fits[step], name) || slices.Contains(behind[step], name) {
				if err != nil || ts[1].older != slices.Contains(behind[step], name) {
					t.Errorf("%s: a node with %q: older %t, %v", step, name, ts[1].older, err)
				}
				continue
			}
			for _, want := range []string{"nothing was changed", "10.0.0.2", nodeCAFile, string(step), describeCA(c.old.Certificate), describeCA(c.next.Certificate), "ca-rotation.json"} {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("%s: a node with %q: %v\nwants %q", step, name, err, want)
				}
			}
			// Only the CAs of a later step tell which step the state should have.
			const hint = "norca-deployer pki rotate-ca --step-from-nodes"
			ofLater := slices.Contains([]string{"old next", "next old", "next"}, name)
			if has := err != nil && strings.Contains(err.Error(), hint); has != (ofLater && step != caCancel) {
				t.Errorf("%s: a node with %q: %v", step, name, err)
			}
			diskOf(ts[0])[nodeCAFile] = pems["other"]
			if err := r.checkClusterCA(ts); err == nil || strings.Contains(err.Error(), hint) {
				t.Errorf("%s: a node with %q and one with another CA: %v", step, name, err)
			}
		}

		// A node that cannot tell, and one that nobody reached.
		ts := c.nodes()
		diskOf(ts[0])[nodeCAFile] = pems["other"]
		ts[0].err = errors.New("not reached")
		if err := r.checkClusterCA(ts); err != nil {
			t.Errorf("%s: %v", step, err)
		}
		ts = c.nodes()
		ts[0].conn = brokenExists{ts[0].conn}
		if err := r.checkClusterCA(ts); err == nil || !strings.Contains(err.Error(), "permission denied") || !strings.Contains(err.Error(), "nothing was changed") {
			t.Errorf("%s: %v", step, err)
		}
	}
}

// A copy of the directory from before the rotation knows nothing about it. It would take the next
// CA from the nodes again, so the run says that a node has a CA which the directory has not.
func TestCheckClusterCA_OldCopy(t *testing.T) {
	other, err := pki.NewCA("other", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := newRotationCase(t, nil, true)
	old, next := string(c.old.CertPEM), string(c.next.CertPEM)
	for _, tt := range []struct {
		name string
		file string // the CA file of the directory
		node string
		want string // the CA in the warning, "" for no warning
	}{
		{"the same", old, old, ""},
		{"a new node", old, "", ""},
		{"no certificate", old, "nothing", ""},
		{"a rotation that the directory does not know", old, old + next, describeCA(c.next.Certificate)},
		{"a chain", old + string(other.CertPEM), old + string(other.CertPEM), ""},
		{"a chain of the user that is shorter now", old, old + string(other.CertPEM), describeCA(other.Certificate)},
		{"a chain and a rotation", old + string(other.CertPEM), old + string(other.CertPEM) + next, describeCA(c.next.Certificate)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			writeFiles(t, c.plan.BaseDir(), map[string]string{ownCACert: tt.file})
			r := storeRunner(c.plan, nil)
			var out strings.Builder
			r.Out = &out
			if err := r.loadPKI(); err != nil {
				t.Fatal(err)
			}
			ts := c.nodes()
			if tt.node != "" {
				diskOf(ts[1])[nodeCAFile] = []byte(tt.node)
			}
			if err := r.checkClusterCA(ts); err != nil {
				t.Fatal(err)
			}
			_, warning, warned := strings.Cut(out.String(), "    [WARN] ")
			if warned != (tt.want != "") {
				t.Fatalf("got %q", out.String())
			}
			if !warned {
				return
			}
			for _, want := range []string{"10.0.0.2", nodeCAFile, tt.want, "old copy", "pki rotate-ca"} {
				if !strings.Contains(warning, want) {
					t.Errorf("%s\nwants %q", warning, want)
				}
			}
			if strings.Contains(warning, "10.0.0.1") || strings.Contains(warning, describeCA(c.old.Certificate)) || strings.Count(warning, "\n") != 1 {
				t.Errorf("it names a node or a CA that is right, or has more lines:\n%s", warning)
			}
		})
	}
}

type brokenExists struct{ connector.Connector }

func (brokenExists) FileExists(string) (bool, error) { return false, errors.New("permission denied") }

// A plan with another CA is told about the rotation of the directory when its nodes have one
// of its CAs.
func TestCheckClusterCA_AnotherRotation(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caTrust)
	cert, key := testCA(t, func(*x509.Certificate) {})
	writeFiles(t, c.plan.BaseDir(), map[string]string{ownCACert: cert, ownCAKey: key})
	c.nameCA(ownCACert, ownCAKey)
	r := c.loaded(t)
	if string(r.trustedCAs()) != cert {
		t.Errorf("the nodes would get %q", c.names(r.trustedCAs()))
	}
	ts := c.nodes()
	if err := r.checkClusterCA(ts); err != nil {
		t.Error(err)
	}
	diskOf(ts[0])[nodeCAFile] = c.old.CertPEM
	if err := r.checkClusterCA(ts); err == nil || !strings.Contains(err.Error(), "ca-rotation.json") || !strings.Contains(err.Error(), "set up with another CA") {
		t.Errorf("got %v", err)
	}
}

// A plan of the directory with a CA of its own is not held up.
func TestApply_AnotherCADuringARotation(t *testing.T) {
	c := newReadCluster(t, spiffePlan)
	cert, key := testCA(t, func(*x509.Certificate) {})
	writeFiles(t, c.plan.BaseDir(), map[string]string{ownCACert: cert, ownCAKey: key})
	managed := loadPlanFile(t, filepath.Join(c.plan.BaseDir(), "plan.yaml"))
	r := storeRunner(managed, nil)
	r.Out = io.Discard
	if err := r.initPKI(); err != nil {
		t.Fatal(err)
	}
	if _, err := rotateCA(managed, nil, RotateCAOptions{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	c.plan.Security.PKI.CACertPath, c.plan.Security.PKI.CAKeyPath = ownCACert, ownCAKey
	c.apply(t)
}

// An intermediate CA is signed by the CA that signs at the step, and its chain has no other
// one.
func TestIssueNodeCA_Rotation(t *testing.T) {
	for _, configured := range []bool{false, true} {
		for _, step := range allCASteps {
			c := newRotationCase(t, testVault(t), configured).at(t, step)
			signer := "old"
			if step == caIssue || step == caDrop {
				signer = "next"
			}
			node, err := IssueNodeCA(c.plan, NodeCAOptions{Vault: c.vault})
			if err != nil {
				t.Fatalf("%s: %v", step, err)
			}
			inter, err := IssueIntermediate(c.plan, IntermediateOptions{Vault: c.vault, Name: "mesh", Years: 1})
			if err != nil {
				t.Fatalf("%s: %v", step, err)
			}
			for _, files := range [][]string{node, inter} {
				chain := []byte(readFile(t, files[2]))
				if got := c.names(chain); got != "another "+signer {
					t.Errorf("%s: the chain of %s has %q", step, files[0], got)
				}
				if certs := pemCertificates(chain); certs[0].CheckSignatureFrom(certs[1]) != nil {
					t.Errorf("%s: %s is not signed by its chain", step, files[0])
				}
			}
		}
	}
	// A plan with another CA issues with that one.
	c := newRotationCase(t, nil, false).at(t, caIssue)
	cert, key := testCA(t, func(*x509.Certificate) {})
	writeFiles(t, c.plan.BaseDir(), map[string]string{ownCACert: cert, ownCAKey: key})
	c.nameCA(ownCACert, ownCAKey)
	if files, err := IssueNodeCA(c.plan, NodeCAOptions{}); err != nil || !strings.HasSuffix(readFile(t, files[2]), cert) {
		t.Errorf("another CA: %v", err)
	}
	c = newRotationCase(t, nil, false).at(t, caIssue)
	if err := os.Remove(c.path("certs/norca-ca-next-key.pem")); err != nil {
		t.Fatal(err)
	}
	if _, err := IssueNodeCA(c.plan, NodeCAOptions{}); !errors.Is(err, errNoCAKey) || !strings.Contains(err.Error(), "norca-ca-next-key.pem") {
		t.Errorf("without the key: %v", err)
	}
	c = newRotationCase(t, nil, false).at(t, caIssue)
	writeFiles(t, c.plan.BaseDir(), map[string]string{rotationState: "{"})
	if _, err := IssueNodeCA(c.plan, NodeCAOptions{}); err == nil || !strings.Contains(err.Error(), "ca-rotation.json") {
		t.Errorf("with a broken state: %v", err)
	}
}

// The commands that issue with the CA are no runs of the rotation: a change that stopped waits for
// the next apply.
func TestIssueNodeCA_LeavesTheRotation(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caTrust)
	f := c.files()
	f.disk = &stoppingDisk{f.disk, 1}
	if err := f.advance(c.rot, caIssue); !errors.Is(err, errStopped) || c.rot.Step != caIssue {
		t.Fatalf("step %s, %v", c.rot.Step, err)
	}
	before := dirTree(t, c.plan.BaseDir())
	var issued []string
	for _, issue := range []func() ([]string, error){
		func() ([]string, error) { return IssueNodeCA(c.plan, NodeCAOptions{}) },
		func() ([]string, error) {
			return IssueIntermediate(c.plan, IntermediateOptions{Name: "mesh", Years: 1})
		},
	} {
		files, err := issue()
		if err != nil {
			t.Fatal(err)
		}
		issued = append(issued, files...)
	}
	for _, path := range issued {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	after := dirTree(t, c.plan.BaseDir())
	delete(before, c.path("certs")) // the time of the directory
	delete(after, c.path("certs"))
	sameTree(t, before, after)
}

// What the old CA signs is of no use after the rotation, and the one who issues it learns that.
func TestSignerWarning(t *testing.T) {
	for _, step := range allCASteps {
		c := newRotationCase(t, testVault(t), false).at(t, step)
		before := dirTree(t, c.plan.BaseDir())
		got, err := SignerWarning(c.plan, c.vault)
		if err != nil {
			t.Fatal(err)
		}
		if want := step == caPrepared || step == caTrust; (got != "") != want {
			t.Errorf("%s: got %q", step, got)
		} else if want {
			for _, w := range []string{string(step), describeCA(c.old.Certificate), `"issue"`, "--force"} {
				if !strings.Contains(got, w) {
					t.Errorf("%s: %s\nwants %q", step, got, w)
				}
			}
		}
		sameTree(t, before, dirTree(t, c.plan.BaseDir()))
	}
	if got, err := SignerWarning(newRotationCase(t, nil, false).plan, nil); got != "" || err != nil {
		t.Errorf("without a rotation: %q, %v", got, err)
	}
	c := newRotationCase(t, nil, false).at(t, caTrust)
	cert, key := testCA(t, func(*x509.Certificate) {})
	writeFiles(t, c.plan.BaseDir(), map[string]string{ownCACert: cert, ownCAKey: key})
	c.nameCA(ownCACert, ownCAKey)
	if got, err := SignerWarning(c.plan, nil); got != "" || err != nil {
		t.Errorf("a plan with another CA: %q, %v", got, err)
	}
}

// agent is what an agent has on its disk at a step.
type agent struct {
	pool *x509.CertPool
	cert tls.Certificate
}

func newAgent(t *testing.T, c *rotationCase, step caStep, server bool) agent {
	t.Helper()
	rot := *c.rot
	rot.Step = step
	signer := c.old
	if step.nextSigns() {
		signer = c.next
	}
	id := pki.ClientIdentity("eu")
	if server {
		id = pki.ServerIdentity("eu", []string{"10.0.0.1"}, nil)
	}
	bundle, err := signer.IssueFor(id, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	a := agent{pool: x509.NewCertPool()}
	if a.cert, err = tls.X509KeyPair(bundle.CertPEM, bundle.KeyPEM); err != nil || !a.pool.AppendCertsFromPEM(rot.trusted()) {
		t.Fatalf("the agent of %s: %v", step, err)
	}
	return a
}

// connect makes a TLS connection between two agents, and returns the error of it. It uses no
// socket: a program that looks into TLS connections could change the certificates there.
func connect(client, server agent, clientCert tls.ClientAuthType) error {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	done := make(chan error, 1)
	go func() {
		s := tls.Server(b, &tls.Config{Certificates: []tls.Certificate{server.cert}, ClientCAs: server.pool, ClientAuth: clientCert, MinVersion: tls.VersionTLS12})
		err := s.Handshake()
		if err == nil {
			_, err = s.Write([]byte("x"))
		}
		if err != nil {
			_ = b.Close()
		}
		done <- err
	}()
	conf := &tls.Config{RootCAs: client.pool, ServerName: "server.eu.norca", MinVersion: tls.VersionTLS12}
	if clientCert != tls.NoClientCert {
		conf.Certificates = []tls.Certificate{client.cert}
	}
	conn := tls.Client(a, conf)
	err := conn.Handshake()
	if err == nil { // TLS 1.3 tells a client only now that the server refused its certificate
		_, err = conn.Read(make([]byte, 1))
	}
	if err != nil {
		_ = a.Close()
	}
	return errors.Join(err, <-done)
}

// Agents of two steps that follow each other connect both ways, so a rolling restart cuts
// nobody off. Those of trust and drop do not: this is why there is a step between them.
func TestTLS_NeighbouringSteps(t *testing.T) {
	c := newRotationCase(t, nil, true)
	servers, clients := map[caStep]agent{}, map[caStep]agent{}
	for _, step := range allCASteps {
		servers[step], clients[step] = newAgent(t, c, step, true), newAgent(t, c, step, false)
	}
	for _, tt := range []struct {
		a, b caStep
		want bool
	}{
		{caPrepared, caPrepared, true}, {caPrepared, caTrust, true}, {caTrust, caTrust, true}, {caTrust, caIssue, true},
		{caIssue, caIssue, true}, {caIssue, caDrop, true}, {caDrop, caDrop, true}, {caTrust, caCancel, true},
		{caTrust, caDrop, false}, {caPrepared, caIssue, false}, {caPrepared, caDrop, false}, {caIssue, caCancel, false},
	} {
		for _, pair := range [][2]caStep{{tt.a, tt.b}, {tt.b, tt.a}} {
			for from, client := range map[string]agent{"server": servers[pair[0]], "client": clients[pair[0]]} {
				if err := connect(client, servers[pair[1]], tls.RequireAndVerifyClientCert); (err == nil) != tt.want {
					t.Errorf("RPC from a %s at %s to a server at %s: %v", from, pair[0], pair[1], err)
				}
			}
			if err := connect(clients[pair[0]], servers[pair[1]], tls.NoClientCert); tt.want && err != nil {
				t.Errorf("HTTP from %s to %s: %v", pair[0], pair[1], err)
			}
		}
	}
	// The API without client certificates is cut off in one direction.
	if err := connect(clients[caDrop], servers[caTrust], tls.NoClientCert); err == nil {
		t.Error("HTTP from drop to trust connects")
	}
}

// The steps give an agent that the plan says what fits says about it.
func TestTLS_FitsFollowsTheSteps(t *testing.T) {
	c := newRotationCase(t, nil, true)
	for step, next := range caStepsAfter {
		for _, to := range next {
			for _, node := range []caStep{step, to} {
				rot := *c.rot
				rot.Step = node
				if fits, behind := to.fits(rot.levelOf(pemCertificates(rot.trusted()))); !fits || behind {
					t.Errorf("a node of %s cannot go on to %s", node, to)
				}
			}
		}
	}
}

// With one or two nodes there is no majority of nodes, so the record of the region decides.
func TestCompareCAs_FewNodes(t *testing.T) {
	const old, both, next = caHasOld, caHasBoth, caNextSigns
	for _, tt := range []struct {
		name    string
		servers []caLevel
		clients []caLevel
		done    string // the nodes that finished the step before, by the record
		refused string
	}{
		{"a server that was away", []caLevel{old}, nil, "", ""},
		{"a server that was restored", []caLevel{old}, nil, "s0", "no majority of the servers"},
		{"a client that was away", []caLevel{both}, []caLevel{old}, "s0", ""},
		{"a client that was restored", []caLevel{both}, []caLevel{old}, "s0 c0", ""},
		{"both were restored", []caLevel{old}, []caLevel{old}, "s0 c0", "no majority of the servers"},
		{"a server and its client", []caLevel{old}, []caLevel{next}, "s0", "no majority of the servers"},
		{"two servers, one was restored", []caLevel{old, next}, nil, "s0 s1", "no majority of the servers"},
		{"two servers, one was away", []caLevel{old, next}, nil, "s1", ""},
		{"two of three servers answer", []caLevel{old, next, caUnread}, nil, "s0 s1", "no majority of the servers"},
		{"three servers, one was restored", []caLevel{old, next, both}, nil, "s0 s1 s2", ""},
		{"three servers, two were restored", []caLevel{old, old, both}, nil, "", "2 of 3 nodes are behind"},
		{"two of three servers, and many clients", []caLevel{old, old, both}, []caLevel{both, both}, "", ""},
		{"three of three servers, and many clients", []caLevel{old, old, old}, []caLevel{both, both, both, both}, "", "only 0 of 3 servers"},
		{"four of five servers, and many clients", []caLevel{old, old, old, old, both}, []caLevel{both, both, both, both, both}, "", "only 1 of 5 servers"},
		{"new nodes do not count", []caLevel{both, both, old, caNoFile, caNoFile}, []caLevel{caNoFile, caNoFile}, "", ""},
		{"new servers do not count", []caLevel{both, old, caNoFile, caNoFile}, []caLevel{both}, "", ""},
		{"half of the nodes", []caLevel{both}, []caLevel{both, old, old}, "", ""},
		{"more than half", []caLevel{both}, []caLevel{old, old}, "", "2 of 3 nodes are behind"},
	} {
		c := newRotationCase(t, nil, false).at(t, caIssue)
		r := c.loaded(t)
		var out strings.Builder
		r.Out = &out
		var ts []*target
		add := func(isMaster bool, prefix string, levels []caLevel) {
			for i, level := range levels {
				n := &config.NodeConfig{Host: fmt.Sprintf("%s%d", prefix, i), Hostname: fmt.Sprintf("%s%d", prefix, i)}
				ts = append(ts, &target{node: n, isMaster: isMaster, caLevel: level, paths: storage.ResolveNodePaths(n, c.plan)})
			}
		}
		add(true, "s", tt.servers)
		add(false, "c", tt.clients)
		for name := range strings.FieldsSeq(tt.done) {
			r.caProgress.Nodes[name] = caTrust
		}
		err := r.compareCAs(ts)
		if (err != nil) != (tt.refused != "") || err != nil && !strings.Contains(err.Error(), tt.refused) {
			t.Errorf("%s: %v", tt.name, err)
		}
		if err == nil && !strings.Contains(out.String(), "[WARN] Nodes have older CAs") {
			t.Errorf("%s: no warning", tt.name)
		}
	}
}

// Only a region with one server has the way out with ca.pem. Of two servers, the one with the new
// CA has no leader, so an apply could not restart the other one.
func TestCompareCAs_WayOut(t *testing.T) {
	const old, next, way = caHasOld, caNextSigns, "came back from an older copy"
	for _, tt := range []struct {
		name       string
		step       caStep
		configured bool
		planNext   bool   // the plan names the next CA already
		levels     string // s: a server, c: a client, each with the old CA, S and C with the next one
		want       []string
	}{
		{"the server", caIssue, false, false, "sC", []string{"put certs/norca-ca.pem on the node [s0] as " + nodeCAFile}},
		{"the server and its client", caIssue, false, false, "sc", []string{"put certs/norca-ca.pem on each of these nodes in the place of its ca.pem"}},
		{"the server and most clients", caIssue, false, false, "sccC", []string{"put certs/norca-ca.pem on each of these nodes in the place of its ca.pem"}},
		{"two servers", caIssue, false, false, "sS", nil},
		{"a CA of the user", caIssue, true, false, "s", []string{"one file with certs/norca-ca-next.pem and then " + ownCACert + " on the node [s0] as " + nodeCAFile}},
		{"a CA of the user, and the plan names the next one", caIssue, true, true, "s", []string{"one file with certs/norca-ca-next.pem and then the file of the old CA (", ") on the node [s0] as "}},
		{"a CA of the user at the last step", caDrop, true, true, "s", []string{"put " + nextCACert + " on the node [s0] as " + nodeCAFile}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newRotationCase(t, nil, tt.configured).at(t, tt.step)
			if tt.planNext {
				c.nameCA(nextCACert, nextCAKey)
			}
			r := c.loaded(t)
			var ts []*target
			for i, kind := range tt.levels {
				name := fmt.Sprintf("%c%d", unicode.ToLower(kind), i)
				n := &config.NodeConfig{Host: name, Hostname: name}
				level := old
				if unicode.IsUpper(kind) {
					level = next
				}
				ts = append(ts, &target{node: n, isMaster: strings.HasPrefix(name, "s"), caLevel: level, paths: storage.ResolveNodePaths(n, c.plan)})
				r.caProgress.Nodes[name] = tt.step
			}
			err := r.compareCAs(ts)
			if err == nil {
				t.Fatal("it is accepted")
			}
			text := strings.ReplaceAll(filepath.ToSlash(err.Error()), filepath.ToSlash(c.plan.BaseDir())+"/", "")
			if strings.Contains(text, way) != (tt.want != nil) {
				t.Errorf("%s", text)
			}
			contains(t, text, tt.want...)
		})
	}
}

// The record says of a server with new files that its agent still runs with the old ones. A server
// that nobody read is still behind, and one that somebody set up again is not. The files alone say
// whether the directory is the one of the cluster.
func TestCompareCAs_BehindInTheRecord(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caIssue)
	r := c.loaded(t)
	var out strings.Builder
	r.Out = &out
	var ts []*target
	for i, level := range []caLevel{caNextSigns, caNextSigns, caNextSigns, caUnread, caNoFile, caNextSigns, caHasOld} {
		n := &config.NodeConfig{Host: fmt.Sprintf("s%d", i), Hostname: fmt.Sprintf("s%d", i)}
		ts = append(ts, &target{node: n, isMaster: true, caLevel: level, paths: storage.ResolveNodePaths(n, c.plan)})
	}
	r.caProgress.Behind = []string{"s0", "s1", "s2", "s3", "s4", "gone"}
	if err := r.compareCAs(ts); err != nil {
		t.Fatal(err)
	}
	if text := out.String(); strings.Count(text, "node [") != 1 || !strings.Contains(text, "node [s6]") {
		t.Errorf("only s6 has older files:\n%s", text)
	}
	for _, want := range [][]string{{"s0", "s1", "s2", "s3", "s6"}, {"s1", "s2", "s3", "s6"}} {
		if err := r.syncProgress(ts); err != nil {
			t.Fatal(err)
		}
		reg, err := c.reader().readRegion(c.rot, "eu")
		if err != nil || !slices.Equal(reg.Behind, want) {
			t.Errorf("got %+v, %v, want %q behind", reg, err, want)
		}
		ts[0].behind = false
	}
}
