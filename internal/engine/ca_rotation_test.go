// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bufio"
	"bytes"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

// rotationCase is a directory of a plan with a CA and a rotation of it.
type rotationCase struct {
	plan      *config.DeploymentPlan
	vault     *crypto.Vault
	old, next *pki.CertificateAuthority
	rot       *caRotation
	// cancelled: the rotation was given up before an apply began it.
	cancelled bool
}

// The files of a CA that the plan names, below the directory of the plan. A copy of the
// directory is complete then.
const (
	ownCACert, ownCAKey   = "own/ca.pem", "own/ca-key.pem"
	nextCACert, nextCAKey = "own/next.pem", "own/next-key.pem"
)

// newRotationCase makes a CA as an apply does it, or files that the plan names, and a
// rotation in memory whose next CA is not on the disk yet.
func newRotationCase(t *testing.T, vault *crypto.Vault, configured bool) *rotationCase {
	t.Helper()
	c := &rotationCase{plan: loadPlan(t, spiffePlan), vault: vault}
	var err error
	if configured {
		c.nameCA(ownCACert, ownCAKey)
		if c.old, err = pki.NewCA("external", 10, nil); err != nil {
			t.Fatal(err)
		}
		writeFiles(t, c.plan.BaseDir(), map[string]string{ownCACert: string(c.old.CertPEM), ownCAKey: string(c.old.KeyPEM)})
	} else {
		r := storeRunner(c.plan, vault)
		r.Out = io.Discard // the tests run in parallel
		if err = r.initPKI(); err != nil {
			t.Fatal(err)
		}
		certPath, keyPath, _ := caPaths(c.plan)
		if c.old, err = loadCA(state.OpenReadOnly(c.plan, vault), certPath, keyPath); err != nil {
			t.Fatal(err)
		}
	}
	if c.next, err = pki.NewCA("next", 10, nil); err != nil {
		t.Fatal(err)
	}
	if configured {
		writeFiles(t, c.plan.BaseDir(), map[string]string{nextCACert: string(c.next.CertPEM), nextCAKey: string(c.next.KeyPEM)})
	}
	c.rot = newCARotation(c.old, c.next, time.Now())
	c.rot.Configured = configured
	return c
}

func (c *rotationCase) nameCA(cert, key string) {
	c.plan.Security.PKI.CACertPath, c.plan.Security.PKI.CAKeyPath = cert, key
}

func (c *rotationCase) files() caRotationFiles {
	return newCARotationFiles(c.plan, state.New(c.plan, c.vault), false)
}

func (c *rotationCase) reader() caRotationFiles {
	return newCARotationFiles(c.plan, state.OpenReadOnly(c.plan, c.vault), true)
}

// at brings the rotation to a step, on the disk too.
func (c *rotationCase) at(t *testing.T, step caStep) *rotationCase {
	t.Helper()
	f := c.files()
	if err := f.prepare(c.rot, c.next.KeyPEM); err != nil {
		t.Fatal(err)
	}
	way := map[caStep][]caStep{caTrust: {caTrust}, caIssue: {caTrust, caIssue}, caDrop: {caTrust, caIssue, caDrop}, caCancel: {caTrust, caCancel}}
	for _, to := range way[step] {
		if to == caDrop && c.rot.Configured {
			c.nameCA(nextCACert, nextCAKey)
			f = c.files()
		}
		if err := f.advance(c.rot, to); err != nil {
			t.Fatalf("to %s: %v", to, err)
		}
	}
	return c
}

// copied is the case in a copy of its directory.
func (c *rotationCase) copied(t *testing.T) *rotationCase {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(c.plan.BaseDir())); err != nil {
		t.Fatal(err)
	}
	res := *c
	res.plan = loadPlanFile(t, filepath.Join(dir, "plan.yaml"))
	res.plan.Security.PKI.CACertPath, res.plan.Security.PKI.CAKeyPath = c.plan.Security.PKI.CACertPath, c.plan.Security.PKI.CAKeyPath
	rot := *c.rot
	res.rot = &rot
	return &res
}

func (c *rotationCase) path(name string) string {
	return filepath.Join(c.plan.BaseDir(), filepath.FromSlash(name))
}

// privateKeys are the names of the private keys in the directory, by the file that has
// them. A key in plain text in a file of the deployer is an error with a master key.
func (c *rotationCase) privateKeys(t *testing.T) map[string]string {
	t.Helper()
	res := map[string]string{}
	err := filepath.WalkDir(c.plan.BaseDir(), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text := strings.TrimSpace(string(data))
		rel, err := filepath.Rel(c.plan.BaseDir(), path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(text, crypto.EncryptedPrefix) {
			if text, err = c.vault.Decrypt(text); err != nil {
				return err
			}
		} else if c.vault != nil && strings.Contains(text, "PRIVATE KEY") && !strings.HasPrefix(rel, "own/") {
			t.Errorf("%s has a private key in plain text", rel)
		}
		switch text = strings.TrimSpace(text); text {
		case strings.TrimSpace(string(c.old.KeyPEM)):
			res[rel] = "old"
		case strings.TrimSpace(string(c.next.KeyPEM)):
			res[rel] = "next"
		default:
			if strings.Contains(text, "PRIVATE KEY") {
				res[rel] = "another"
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// names are the CAs of a PEM file, in their order.
func (c *rotationCase) names(data []byte) string {
	var res []string
	for _, cert := range pemCertificates(data) {
		switch {
		case cert.Equal(c.old.Certificate):
			res = append(res, "old")
		case cert.Equal(c.next.Certificate):
			res = append(res, "next")
		default:
			res = append(res, "another")
		}
	}
	return strings.Join(res, " ")
}

// certFiles are the CAs of each certificate file of the deployer.
func (c *rotationCase) certFiles(t *testing.T) map[string]string {
	t.Helper()
	res := map[string]string{}
	for _, name := range []string{"norca-ca.pem", "norca-ca-next.pem"} {
		data, err := os.ReadFile(c.path("certs/" + name))
		if err == nil {
			res["certs/"+name] = c.names(data)
		} else if !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(c.path("certs/retired"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), "-key.pem") {
			res["certs/retired"] = c.names([]byte(readFile(t, c.path("certs/retired/"+e.Name()))))
		}
	}
	return res
}

func sameMap(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s: %v, want %v", what, got, want)
	}
}

// layout are the files that a step has once it is settled.
func (c *rotationCase) layout(step caStep, lostKey bool) (certs, keys map[string]string) {
	retiredKey := "certs/retired/norca-ca-" + fingerprint(c.old.Certificate)[:16] + "-key.pem"
	certs, keys = map[string]string{}, map[string]string{}
	if step == caCancel || c.cancelled {
		certs["certs/retired"] = "next"
		keys["certs/retired/norca-ca-"+fingerprint(c.next.Certificate)[:16]+"-key.pem"] = "next"
	}
	if c.rot.Configured {
		keys[ownCAKey], keys[nextCAKey] = "old", "next"
		if step != caDrop && step != "" && step != caCancel {
			certs["certs/norca-ca-next.pem"], keys["certs/norca-ca-next-key.pem"] = "next", "next"
		}
		return certs, keys
	}
	trusted := map[caStep]string{"": "old", caPrepared: "old", caTrust: "old next", caIssue: "next old", caDrop: "next", caCancel: "old"}
	certs["certs/norca-ca.pem"] = trusted[step]
	switch step {
	case caPrepared, caTrust, caIssue:
		certs["certs/norca-ca-next.pem"] = "next"
		keys["certs/norca-ca-key.pem"], keys["certs/norca-ca-next-key.pem"] = "old", "next"
	case caDrop:
		certs["certs/retired"] = "old"
		keys["certs/norca-ca-key.pem"], keys[retiredKey] = "next", "old"
	default:
		keys["certs/norca-ca-key.pem"] = "old"
	}
	if lostKey {
		for name, key := range keys {
			if key == "old" {
				delete(keys, name)
			}
		}
	}
	return certs, keys
}

// settled checks the directory after a run that finished.
func (c *rotationCase) settled(t *testing.T, step caStep, lostKey bool) {
	t.Helper()
	certs, keys := c.layout(step, lostKey)
	sameMap(t, "the certificates", c.certFiles(t), certs)
	sameMap(t, "the keys", c.privateKeys(t), keys)
}

// readable checks that a run that only reads has the right CAs, whatever a stop left.
func (c *rotationCase) readable(t *testing.T, step caStep, lostKey bool) {
	t.Helper()
	before := dirTree(t, c.plan.BaseDir())
	rot, err := c.reader().read()
	if err != nil {
		t.Errorf("read: %v", err)
		return
	}
	sameTree(t, before, dirTree(t, c.plan.BaseDir()))
	if rot == nil {
		if step != "" {
			t.Errorf("no rotation, want step %s", step)
		}
		return
	}
	if rot.Step != step {
		t.Errorf("step %s, want %s", rot.Step, step)
		return
	}
	set, err := c.reader().set(rot, true)
	if err != nil {
		t.Errorf("set: %v", err)
		return
	}
	wantTrusted := map[caStep]string{caPrepared: "old", caTrust: "old next", caIssue: "next old", caDrop: "next", caCancel: "old"}[step]
	if got := c.names(set.Trusted); got != wantTrusted {
		t.Errorf("trusted %q, want %q", got, wantTrusted)
	}
	signer, noKey := c.old, lostKey
	if step == caIssue || step == caDrop {
		signer, noKey = c.next, false
	}
	if !set.Signer.Certificate.Equal(signer.Certificate) {
		t.Errorf("the signer is %s", set.Signer.Certificate.Subject)
	}
	if (set.Signer.PrivateKey == nil) != noKey || set.NoKey != noKey {
		t.Errorf("the signer has a key: %t, NoKey %t, want no key: %t", set.Signer.PrivateKey != nil, set.NoKey, noKey)
	}
}

var errStopped = errors.New("the run stops here")

// stoppingDisk does left changes and then nothing any more, as a process that is killed. A
// write that it does not finish leaves its temporary file.
type stoppingDisk struct {
	caDisk

	left int
}

func (d *stoppingDisk) stop() bool {
	d.left--
	return d.left < 0
}

func (d *stoppingDisk) write(path string, data []byte, perm os.FileMode) error {
	if d.stop() {
		return errors.Join(errStopped, os.WriteFile(path+".tmp", data[:len(data)/2], perm))
	}
	return d.caDisk.write(path, data, perm)
}

func (d *stoppingDisk) writeKey(path string, key []byte) error {
	if d.stop() {
		return errStopped
	}
	return d.caDisk.writeKey(path, key)
}

func (d *stoppingDisk) rename(from, to string) error {
	if d.stop() {
		return errStopped
	}
	return d.caDisk.rename(from, to)
}

func (d *stoppingDisk) remove(path string) error {
	if d.stop() {
		return errStopped
	}
	return d.caDisk.remove(path)
}

// A change of the rotation can stop before each of its writes, and so can the run that
// repairs it. No stop loses a key, no run in between reads the wrong CAs, and the last run
// leaves the files of one step.
func TestCARotationFiles_StopAtEveryPoint(t *testing.T) {
	vault := testVault(t)
	for _, kind := range []struct {
		name       string
		vault      *crypto.Vault
		configured bool
		lostKey    bool
	}{
		{"own CA", vault, false, false},
		{"own CA in plain text", nil, false, false},
		{"own CA without its key", vault, false, true},
		{"configured CA", vault, true, false},
	} {
		for _, move := range []struct{ from, to caStep }{
			{"", caPrepared}, {caPrepared, caTrust}, {caTrust, caIssue}, {caIssue, caDrop}, {caPrepared, caCancel}, {caTrust, caCancel},
		} {
			t.Run(fmt.Sprintf("%s/%s to %s", kind.name, move.from, move.to), func(t *testing.T) {
				t.Parallel()
				c := newRotationCase(t, kind.vault, kind.configured)
				c.rot.LostKey = kind.lostKey
				if move.from != "" {
					c.at(t, move.from)
				}
				if kind.lostKey {
					if err := os.Remove(caKeyFile(c.plan)); err != nil {
						t.Fatal(err)
					}
				}
				if move.to == caDrop && kind.configured {
					c.nameCA(nextCACert, nextCAKey)
				}
				end := move.to
				if move.from == caPrepared && end == caCancel {
					end = "" // no node knows the next CA, so nothing is left
				}
				stops := 0
				for ; ; stops++ {
					now := c.copied(t)
					f := now.files()
					f.disk = &stoppingDisk{f.disk, stops}
					var err error
					switch {
					case move.from == "":
						err = f.prepare(now.rot, c.next.KeyPEM)
					case move.to == caCancel:
						err = f.cancel(now.rot, false)
					default:
						err = f.advance(now.rot, move.to)
					}
					if err == nil {
						now.cancelled = end == "" && move.to == caCancel
						now.settled(t, end, kind.lostKey)
						now.readable(t, end, kind.lostKey)
						break
					}
					if !errors.Is(err, errStopped) {
						t.Fatalf("stop %d: %v", stops, err)
					}
					now.repairs(t, stops, move.from, end, kind.lostKey)
				}
				if stops == 0 {
					t.Error("nothing was written")
				}
			})
		}
	}
}

// repairs reads the rotation after a change that stopped, with a run that stops itself at
// each point, and then with one that does not.
func (c *rotationCase) repairs(t *testing.T, stop int, from, to caStep, lostKey bool) {
	t.Helper()
	step := from
	if data, err := os.ReadFile(c.path("certs/ca-rotation.json")); err == nil {
		var rot caRotation
		if err := json.Unmarshal(data, &rot); err != nil {
			t.Fatalf("stop %d: the state is broken: %v", stop, err)
		}
		if rot.Step != from {
			step = to
		}
		c.cancelled = rot.NotBegun
		keys := c.privateKeys(t)
		if !lostKey && !slices.Contains(mapValues(keys), "old") || !slices.Contains(mapValues(keys), "next") {
			t.Errorf("stop %d: a key is lost, there are %v", stop, keys)
		}
		if step != "" {
			c.readable(t, step, lostKey)
		}
	}
	for again := 0; ; again++ {
		next := c.copied(t)
		f := next.files()
		f.disk = &stoppingDisk{f.disk, again}
		_, err := f.read()
		if err != nil && !errors.Is(err, errStopped) {
			t.Fatalf("stop %d, then %d: %v", stop, again, err)
		}
		last := err == nil
		if _, err := next.files().read(); err != nil {
			t.Fatalf("stop %d, then %d: the last run: %v", stop, again, err)
		}
		keys := next.privateKeys(t)
		if step == "" && from == "" {
			delete(keys, "certs/norca-ca-new-"+fingerprint(c.next.Certificate)[:16]+"-key.pem") // of a rotation that never began
			_, want := next.layout("", lostKey)
			sameMap(t, "the keys", keys, want)
		} else {
			next.settled(t, step, lostKey)
		}
		next.readable(t, step, lostKey)
		if t.Failed() {
			t.Fatalf("stop %d, then %d", stop, again)
		}
		if last {
			return
		}
	}
}

func mapValues(m map[string]string) []string {
	var res []string
	for _, v := range m {
		res = append(res, v)
	}
	return res
}

// A step has one file of CAs for the nodes and one CA that signs.
func TestCASet(t *testing.T) {
	for _, configured := range []bool{false, true} {
		for _, tt := range []struct {
			step    caStep
			trusted string
			signer  string
			// The files of the signer, of a CA that the deployer keeps and of one that the plan names.
			cert, key       string
			planCert, planK string
		}{
			{caPrepared, "old", "old", "certs/norca-ca.pem", "certs/norca-ca-key.pem", ownCACert, ownCAKey},
			{caTrust, "old next", "old", "certs/norca-ca.pem", "certs/norca-ca-key.pem", ownCACert, ownCAKey},
			{caIssue, "next old", "next", "certs/norca-ca-next.pem", "certs/norca-ca-next-key.pem", "certs/norca-ca-next.pem", "certs/norca-ca-next-key.pem"},
			{caDrop, "next", "next", "certs/norca-ca.pem", "certs/norca-ca-key.pem", nextCACert, nextCAKey},
			{caCancel, "old", "old", "certs/norca-ca.pem", "certs/norca-ca-key.pem", ownCACert, ownCAKey},
		} {
			t.Run(fmt.Sprintf("%s, configured %t", tt.step, configured), func(t *testing.T) {
				c := newRotationCase(t, testVault(t), configured).at(t, tt.step)
				set, err := c.files().set(c.rot, true)
				if err != nil {
					t.Fatal(err)
				}
				if got := c.names(set.Trusted); got != tt.trusted || set.Step != tt.step {
					t.Errorf("step %s: trusted %q, want %q", set.Step, got, tt.trusted)
				}
				if got := c.names(set.Signer.CertPEM); got != tt.signer || set.Signer.PrivateKey == nil || set.NoKey {
					t.Errorf("signer %q with a key %t, want %q", got, set.Signer.PrivateKey != nil, tt.signer)
				}
				cert, key := tt.cert, tt.key
				if configured {
					cert, key = tt.planCert, tt.planK
				}
				if set.CertPath != c.path(cert) || set.KeyPath != c.path(key) {
					t.Errorf("files %s and %s, want %s and %s", set.CertPath, set.KeyPath, cert, key)
				}
				// A run that only reads has no use for the key.
				if set, err = c.reader().set(c.rot, false); err != nil || set.Signer.PrivateKey != nil || set.NoKey {
					t.Errorf("without the key: %+v, %v", set, err)
				}
			})
		}
	}
}

// The nodes keep their file byte for byte while the old CA is the only one, so preparing a
// rotation and taking it back restarts no agent.
func TestCARotation_KeepsTheBytesOfTheCA(t *testing.T) {
	c := newRotationCase(t, nil, true)
	text := "Certificate of the \xe1 user\r\n" + strings.TrimSpace(string(c.old.CertPEM)) // no line break at the end
	writeFiles(t, c.plan.BaseDir(), map[string]string{ownCACert: text})
	c.old.CertPEM = []byte(text)
	c.rot = newCARotation(c.old, c.next, time.Now())
	c.rot.Configured = true
	c.at(t, caTrust)
	rot, err := c.reader().read()
	if err != nil {
		t.Fatal(err)
	}
	if got := string(rot.trusted()); got != text+"\n"+string(c.next.CertPEM) || c.names(rot.trusted()) != "old next" {
		t.Errorf("trust: %q", got)
	}
	if err := c.files().advance(c.rot, caCancel); err != nil {
		t.Fatal(err)
	}
	if rot, err = c.reader().read(); err != nil || string(rot.trusted()) != text {
		t.Errorf("after the cancel: %v, %q", err, rot.trusted())
	}
}

// A node can take the files of a step when it has those of the step or of the one before.
func TestCAStep_Fits(t *testing.T) {
	c := newRotationCase(t, nil, true)
	other, err := pki.NewCA("other", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*x509.Certificate{"old": c.old.Certificate, "next": c.next.Certificate, "other": other.Certificate}
	const behind = "behind"
	for step, nodes := range map[caStep]map[string]string{
		caPrepared: {"old": "fits"},
		caTrust:    {"old": "fits", "old next": "fits"},
		caIssue:    {"old": behind, "old next": "fits", "next old": "fits"},
		caDrop:     {"old": behind, "old next": behind, "next old": "fits", "next": "fits"},
		caCancel:   {"old": "fits", "old next": "fits"},
	} {
		for _, node := range []string{"", "old", "next", "old next", "next old", "other", "old other", "old next other", "other next", "old old"} {
			var certs []*x509.Certificate
			for name := range strings.FieldsSeq(node) {
				certs = append(certs, byName[name])
			}
			got := ""
			if fits, isBehind := step.fits(c.rot.levelOf(certs)); isBehind {
				got = behind
			} else if fits {
				got = "fits"
			}
			if want := nodes[node]; got != want && node != "" || node == "" && got != "fits" {
				t.Errorf("%s: a node with %q: %q", step, node, got)
			}
		}
		if fits, _ := step.fits(caUnread); fits {
			t.Errorf("%s: a node that nobody read fits", step)
		}
	}
}

func TestCARotationFiles_Advance(t *testing.T) {
	steps := []caStep{caPrepared, caTrust, caIssue, caDrop, caCancel}
	allowed := map[caStep]string{caPrepared: "trust cancel", caTrust: "issue cancel", caIssue: "drop"}
	for _, from := range steps {
		c := newRotationCase(t, nil, false).at(t, from)
		for _, to := range steps {
			if slices.Contains(strings.Fields(allowed[from]), string(to)) {
				continue // TestCARotationFiles_StopAtEveryPoint
			}
			before := dirTree(t, c.plan.BaseDir())
			if err := c.files().advance(c.rot, to); err == nil {
				t.Errorf("%s to %s is accepted", from, to)
			}
			if c.rot.Step != from {
				t.Errorf("%s to %s: the step is %s now", from, to, c.rot.Step)
			}
			sameTree(t, before, dirTree(t, c.plan.BaseDir()))
		}
	}
}

// A change that could not write its state did not happen, in memory either.
func TestCARotationFiles_AdvanceFullDisk(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caPrepared)
	f := c.files()
	f.disk = &stoppingDisk{f.disk, 0}
	if err := f.advance(c.rot, caTrust); !errors.Is(err, errStopped) || c.rot.Step != caPrepared {
		t.Errorf("step %s, %v", c.rot.Step, err)
	}
}

// failingDisk cannot write certificates and the state, as one that is full.
type failingDisk struct{ caDisk }

func (failingDisk) write(string, []byte, os.FileMode) error { return errStopped }

// A rotation that could not begin leaves no key behind, and a run after it can begin one.
func TestCARotationFiles_PrepareFullDisk(t *testing.T) {
	c := newRotationCase(t, nil, false)
	f := c.files()
	f.disk = failingDisk{f.disk}
	if err := f.prepare(c.rot, c.next.KeyPEM); !errors.Is(err, errStopped) {
		t.Fatalf("got %v", err)
	}
	c.settled(t, "", false)
	c.at(t, caTrust)
	c.settled(t, caTrust, false)
}

// killedInPrepare leaves what a run leaves that was killed after it wrote the key of its next CA.
func (c *rotationCase) killedInPrepare(t *testing.T) *pki.CertificateAuthority {
	t.Helper()
	next, err := pki.NewCA("killed", 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := c.files()
	f.disk = &stoppingDisk{f.disk, 1}
	if err := f.prepare(newCARotation(c.old, next, time.Now()), next.KeyPEM); !errors.Is(err, errStopped) {
		t.Fatalf("got %v", err)
	}
	return next
}

// The key of a run that was killed before it wrote its state is never taken for the key of
// another rotation: not of the next one, and not of one that came back from a backup.
func TestCARotationFiles_KeyOfAKilledRun(t *testing.T) {
	c := newRotationCase(t, testVault(t), false)
	c.killedInPrepare(t)
	for _, step := range []caStep{caPrepared, caTrust, caIssue, caDrop} {
		if step == caPrepared {
			c.at(t, step)
		} else if err := c.files().advance(c.rot, step); err != nil {
			t.Fatal(err)
		}
		c.killedInPrepare(t)
		if _, err := c.files().read(); err != nil {
			t.Fatal(err)
		}
		set, err := c.files().set(c.rot, true)
		if err != nil || set.Signer.PrivateKey == nil {
			t.Fatalf("%s: %+v, %v", step, set, err)
		}
		if step != caDrop {
			if _, err := c.files().nextCA(c.rot); err != nil {
				t.Errorf("%s: %v", step, err)
			}
		}
	}
}

// A change that fails leaves the files as they were, and no temporary file with a part of them.
func TestLocalCADisk_Errors(t *testing.T) {
	dir := t.TempDir()
	disk := localCADisk{newRotationCase(t, nil, false).files().store}
	writeFiles(t, dir, map[string]string{"file": "text", "taken/file": "text"})
	before := onlyBelow(dirTree(t, dir), filepath.Join(dir, "taken"))
	taken := filepath.Join(dir, "taken") // no file can have the name of a directory
	for name, change := range map[string]func() error{
		"write":    func() error { return disk.write(taken, []byte("new"), 0o600) },
		"writeKey": func() error { return disk.writeKey(taken, []byte("new")) },
		"rename":   func() error { return disk.rename(filepath.Join(dir, "file"), taken) },
		"remove":   func() error { return disk.remove(taken) },
	} {
		if err := change(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	sameTree(t, before, onlyBelow(dirTree(t, dir), taken))
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Errorf("got %q, %v", entries, err)
	}
	if err := disk.remove(filepath.Join(dir, "none")); err != nil {
		t.Errorf("a file that is not there: %v", err)
	}
}

// doubtfulDisk changes a file and then reports an error, as a disk that fails when it is flushed.
type doubtfulDisk struct {
	caDisk

	path     string // the file with the error
	noRemove bool
}

func (d doubtfulDisk) write(path string, data []byte, perm os.FileMode) error {
	err := d.caDisk.write(path, data, perm)
	if path == d.path {
		err = errors.Join(err, errStopped)
	}
	return err
}

func (d doubtfulDisk) remove(path string) error {
	if d.noRemove && path == d.path {
		return errStopped
	}
	return d.caDisk.remove(path)
}

// The state can be on the disk although its write has an error. The key goes only when the state
// is not there any more: a state without its key would be a next CA that nobody can use.
func TestCARotationFiles_PrepareWithADoubtfulState(t *testing.T) {
	for _, noRemove := range []bool{false, true} {
		c := newRotationCase(t, nil, false)
		f := c.files()
		f.disk = doubtfulDisk{f.disk, f.state, noRemove}
		if err := f.prepare(c.rot, c.next.KeyPEM); !errors.Is(err, errStopped) {
			t.Fatal(err)
		}
		rot, err := c.files().read()
		if err != nil {
			t.Fatal(err)
		}
		if (rot != nil) != noRemove {
			t.Fatalf("the state stays %t: got %+v", noRemove, rot)
		}
		if rot == nil {
			c.settled(t, "", false)
		} else if _, err := c.files().nextCA(rot); err != nil {
			t.Error(err)
		}
	}
}

// A part of a backup can bring back the file that had the new key. The key that the rotation uses
// stays, and the end of the rotation removes both.
func TestCARotationFiles_NewKeyComesBack(t *testing.T) {
	for _, end := range []caStep{caCancel, caDrop} {
		c := newRotationCase(t, testVault(t), false).at(t, caPrepared)
		way := map[caStep][]caStep{caCancel: {caTrust, caCancel}, caDrop: {caTrust, caIssue, caDrop}}[end]
		for _, step := range way {
			if err := os.WriteFile(c.files().newKey(c.rot), []byte("broken"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := c.files().advance(c.rot, step); err != nil {
				t.Fatalf("%s: %v", step, err)
			}
		}
		if !noLocalFile(c.files().newKey(c.rot)) {
			t.Errorf("%s: the file is still there", end)
		}
		c.settled(t, end, false)
	}
}

// Files of the user in certs/ are not those of the rotation, also under a name that looks like it.
// A next CA of the user can be there, and the plan can name it for the drop.
func TestCARotationFiles_LeavesTheUsersFiles(t *testing.T) {
	const cert, key = "certs/norca-ca-new.pem", "certs/norca-ca-new-key.pem"
	for _, configured := range []bool{false, true} {
		for _, way := range [][]caStep{{caTrust, caIssue, caDrop}, {caCancel}, {caTrust, caCancel}} {
			t.Run(fmt.Sprintf("configured %t, %s", configured, way), func(t *testing.T) {
				vault := testVault(t)
				c := newRotationCase(t, vault, configured)
				writeFiles(t, c.plan.BaseDir(), map[string]string{cert: string(c.next.CertPEM), key: string(c.next.KeyPEM)})
				files := func() map[string]string {
					tree := dirTree(t, c.plan.BaseDir())
					return map[string]string{cert: tree[c.path(cert)], key: tree[c.path(key)]}
				}
				before := files()
				c.at(t, caPrepared)
				sameMap(t, "prepared", files(), before)
				for _, step := range way {
					if step == caDrop && configured {
						c.nameCA(cert, key)
						if _, err := c.files().read(); err != nil {
							t.Fatal(err)
						}
						sameMap(t, "the plan names them", files(), before)
					}
					f := c.files()
					change := func() error { return f.advance(c.rot, step) }
					if step == caCancel {
						change = func() error { return f.cancel(c.rot, false) }
					}
					if err := change(); err != nil {
						t.Fatal(err)
					}
					sameMap(t, string(step), files(), before)
				}
			})
		}
	}
}

// A step begins only when the files of the one before are complete, also when nobody read the
// state in between: retire would take the wrong key otherwise.
func TestCARotationFiles_AdvanceSettlesFirst(t *testing.T) {
	c := newRotationCase(t, nil, false)
	f := c.files()
	f.disk = &stoppingDisk{f.disk, 2} // the key and the state
	if err := f.prepare(c.rot, c.next.KeyPEM); !errors.Is(err, errStopped) {
		t.Fatalf("got %v", err)
	}
	for _, step := range []caStep{caTrust, caIssue, caDrop} {
		if err := c.files().advance(c.rot, step); err != nil {
			t.Fatal(err)
		}
		c.settled(t, step, false)
	}
}

// The key of the old CA is only in certs/retired/ once the next one has its place. No run writes
// another key over it: not when a copy of the next key comes back, and not when the same CA is
// rotated again after a backup came back.
func TestCARotationFiles_KeepsRetiredKeys(t *testing.T) {
	const nextKey = "certs/norca-ca-next-key.pem"
	t.Run("a copy of the next key", func(t *testing.T) {
		c := newRotationCase(t, testVault(t), false).at(t, caIssue)
		key := readFile(t, c.path(nextKey))
		if err := c.files().advance(c.rot, caDrop); err != nil {
			t.Fatal(err)
		}
		before := readFile(t, caKeyFile(c.plan))
		writeFiles(t, c.plan.BaseDir(), map[string]string{nextKey: key})
		if _, err := c.files().read(); err != nil {
			t.Fatal(err)
		}
		c.settled(t, caDrop, false)
		if readFile(t, caKeyFile(c.plan)) != before {
			t.Error("the key that is in use was written again")
		}
	})
	t.Run("a copy of the next key, and the old one is lost", func(t *testing.T) {
		c := newRotationCase(t, nil, false)
		c.rot.LostKey = true
		if err := os.Remove(caKeyFile(c.plan)); err != nil {
			t.Fatal(err)
		}
		c.at(t, caDrop)
		writeFiles(t, c.plan.BaseDir(), map[string]string{nextKey: string(c.next.KeyPEM)})
		if _, err := c.files().read(); err != nil {
			t.Fatal(err)
		}
		c.settled(t, caDrop, true)
	})
	t.Run("a rotation to the same CA is given up twice", func(t *testing.T) {
		c := newRotationCase(t, nil, false)
		first := "certs/retired/norca-ca-" + fingerprint(c.next.Certificate)[:16]
		writeFiles(t, c.plan.BaseDir(), map[string]string{first + "-key.pem": "of another master key"})
		c.at(t, caCancel)
		for name, want := range map[string]string{first + "-key.pem": "of another master key", first + "-2-key.pem": string(c.next.KeyPEM)} {
			if got := readFile(t, c.path(name)); strings.TrimSpace(got) != strings.TrimSpace(want) {
				t.Errorf("%s has %.30q, want %.30q", name, got, want)
			}
		}
	})
	t.Run("the same CA again", func(t *testing.T) {
		c := newRotationCase(t, nil, false)
		first := "certs/retired/norca-ca-" + fingerprint(c.old.Certificate)[:16]
		writeFiles(t, c.plan.BaseDir(), map[string]string{first + "-key.pem": "of another master key", first + "-2-key.pem": "and one more"})
		c.at(t, caDrop)
		for name, want := range map[string]string{first + "-key.pem": "of another master key", first + "-2-key.pem": "and one more", first + "-3-key.pem": string(c.old.KeyPEM)} {
			if got := readFile(t, c.path(name)); strings.TrimSpace(got) != strings.TrimSpace(want) {
				t.Errorf("%s has %.30q, want %.30q", name, got, want)
			}
		}
		// A master key that comes later protects each of them that has the key of the CA.
		writeFiles(t, c.plan.BaseDir(), map[string]string{first + "-key.pem": string(c.old.KeyPEM)})
		c.vault = testVault(t)
		c.loaded(t)
		c.privateKeys(t) // finds a plain key
	})
	t.Run("a key in its place that nobody can open", func(t *testing.T) {
		c := newRotationCase(t, testVault(t), false).at(t, caDrop)
		c.vault = nil
		writeFiles(t, c.plan.BaseDir(), map[string]string{"certs/norca-ca.pem": ""}) // there is something to repair
		before := dirTree(t, c.plan.BaseDir())
		if _, err := c.files().read(); err != nil {
			t.Fatal(err)
		}
		sameTree(t, onlyBelow(before, caKeyFile(c.plan)), onlyBelow(dirTree(t, c.plan.BaseDir()), caKeyFile(c.plan)))
	})
	t.Run("without the master key", func(t *testing.T) {
		c := newRotationCase(t, testVault(t), false).at(t, caIssue)
		f := c.files()
		f.disk = &stoppingDisk{f.disk, 1} // the state
		if err := f.advance(c.rot, caDrop); !errors.Is(err, errStopped) {
			t.Fatalf("got %v", err)
		}
		if err := f.disk.(*stoppingDisk).caDisk.write(c.files().retiredName(c.rot.Old)+".pem", c.old.CertPEM, 0o600); err != nil {
			t.Fatal(err)
		}
		before := dirTree(t, c.plan.BaseDir())
		vault := c.vault
		c.vault = nil
		if _, err := c.files().read(); !errors.Is(err, state.ErrNoMasterKey) || !strings.Contains(err.Error(), "norca-ca-key.pem") {
			t.Errorf("got %v", err)
		}
		sameTree(t, before, dirTree(t, c.plan.BaseDir()))
		c.vault = vault
		if _, err := c.files().read(); err != nil {
			t.Fatal(err)
		}
		c.settled(t, caDrop, false)
	})
}

// Only the old key can be lost. Without the next one no step can be done.
func TestCASet_LostKeyIsTheOldOne(t *testing.T) {
	c := newRotationCase(t, nil, false)
	c.rot.LostKey = true
	c.at(t, caIssue)
	writeFiles(t, c.plan.BaseDir(), map[string]string{"certs/norca-ca-next-key.pem": "broken"})
	if set, err := c.files().set(c.rot, true); err == nil || !strings.Contains(err.Error(), "norca-ca-next-key.pem") {
		t.Errorf("got %+v, %v", set, err)
	}
}

// Before the nodes trust the next CA, and before it signs, its key is tried. No step begins
// with a key that is lost or another one.
func TestCARotationFiles_NextKeyIsTried(t *testing.T) {
	other, err := pki.NewCA("other", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	const key = "certs/norca-ca-next-key.pem"
	for _, move := range []struct{ from, to caStep }{{caPrepared, caTrust}, {caTrust, caIssue}, {caIssue, caDrop}} {
		for name, set := range map[string]func(c *rotationCase) error{
			"lost":           func(c *rotationCase) error { return os.Remove(c.path(key)) },
			"of another CA":  func(c *rotationCase) error { return os.WriteFile(c.path(key), other.KeyPEM, 0o600) },
			"other password": func(c *rotationCase) error { c.vault = testVault(t); return nil },
		} {
			t.Run(fmt.Sprintf("%s: %s", move.to, name), func(t *testing.T) {
				c := newRotationCase(t, testVault(t), false).at(t, move.from)
				if err := set(c); err != nil {
					t.Fatal(err)
				}
				before := dirTree(t, c.plan.BaseDir())
				err := c.files().advance(c.rot, move.to)
				if err == nil || !strings.Contains(err.Error(), "the key of the next CA") || !strings.Contains(err.Error(), filepath.Base(key)) {
					t.Errorf("got %v", err)
				}
				if c.rot.Step != move.from {
					t.Errorf("the step is %s now", c.rot.Step)
				}
				sameTree(t, before, dirTree(t, c.plan.BaseDir()))
			})
		}
	}
	// A cancel works without the key.
	c := newRotationCase(t, nil, false).at(t, caTrust)
	if err := os.Remove(c.path(key)); err != nil {
		t.Fatal(err)
	}
	if err := c.files().advance(c.rot, caCancel); err != nil {
		t.Error(err)
	}
}

// A rotation can wait for weeks before its next step. When the next CA has ended by then, no step
// begins: there would be no way back from certificates that no agent trusts.
func TestCARotationFiles_NextCAHasEnded(t *testing.T) {
	for _, move := range []struct{ from, to caStep }{{caPrepared, caTrust}, {caTrust, caIssue}, {caIssue, caDrop}} {
		for _, configured := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, configured %t", move.to, configured), func(t *testing.T) {
				c := newRotationCase(t, testVault(t), configured)
				cert, key := testCA(t, func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Minute) })
				next, err := pki.ParseCA([]byte(cert), []byte(key))
				if err != nil {
					t.Fatal(err)
				}
				c.next, c.rot = next, newCARotation(c.old, next, time.Now())
				c.rot.Configured = configured
				if configured {
					writeFiles(t, c.plan.BaseDir(), map[string]string{nextCACert: cert, nextCAKey: key})
				}
				c.at(t, caPrepared)
				c.rot.Step = move.from
				if err := c.files().write(c.rot); err != nil {
					t.Fatal(err)
				}
				if move.to == caDrop && configured {
					c.nameCA(nextCACert, nextCAKey)
				}
				if _, err := c.files().read(); err != nil { // makes the files of the step
					t.Fatal(err)
				}
				before := dirTree(t, c.plan.BaseDir())
				err = c.files().advance(c.rot, move.to)
				if err == nil || !strings.Contains(err.Error(), "ended on") || !strings.Contains(err.Error(), describeCA(next.Certificate)) {
					t.Errorf("got %v", err)
				} else if hint := strings.Contains(err.Error(), "--cancel"); hint != (move.to != caDrop) {
					t.Errorf("the error says that a cancel helps: %t, %v", hint, err)
				}
				if c.rot.Step != move.from {
					t.Errorf("the step is %s now", c.rot.Step)
				}
				sameTree(t, before, dirTree(t, c.plan.BaseDir()))
				if move.to != caDrop {
					if err := c.files().cancel(c.rot, false); err != nil {
						t.Errorf("cancel: %v", err)
					}
				}
			})
		}
	}
}

// The old CA goes only when the plan names files with the next one, and not the copy of the
// rotation, which goes too.
func TestCARotationFiles_DropNeedsThePlan(t *testing.T) {
	for _, tt := range []struct {
		name      string
		cert, key string
		set       func(t *testing.T, c *rotationCase)
		want      string // "": the drop begins
	}{
		{"the old CA", ownCACert, ownCAKey, nil, "security.pki.ca_cert_path"},
		{"the key of the old CA", nextCACert, ownCAKey, nil, "does not belong"},
		{"no key", nextCACert, "own/none.pem", nil, "does not exist"},
		{"the copy of the rotation", "certs/norca-ca-next.pem", "certs/norca-ca-next-key.pem", nil, "copy"},
		{"the copy of the key", nextCACert, "certs/norca-ca-next-key.pem", nil, "copy"},
		{"the certificate of the copy", "certs/norca-ca-next.pem", nextCAKey, nil, "copy"},
		{"the first copy of the key", nextCACert, "", func(t *testing.T, c *rotationCase) {
			t.Helper()
			path := c.files().newKey(c.rot)
			if err := os.WriteFile(path, c.next.KeyPEM, 0o600); err != nil {
				t.Fatal(err)
			}
			c.nameCA(nextCACert, path)
		}, "copy"},
		{"no files", "", "", nil, "security.pki.ca_cert_path"},
		{"the next CA", nextCACert, nextCAKey, nil, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newRotationCase(t, testVault(t), true).at(t, caIssue)
			c.nameCA(tt.cert, tt.key)
			if tt.set != nil {
				tt.set(t, c)
			}
			before := dirTree(t, c.plan.BaseDir())
			err := c.files().advance(c.rot, caDrop)
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want %q", err, tt.want)
			}
			sameTree(t, before, dirTree(t, c.plan.BaseDir()))
		})
	}
}

// The state file and the files beside it must be of one rotation.
func TestCARotationFiles_ReadRefuses(t *testing.T) {
	other, err := pki.NewCA("other", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	const stateFile = "certs/ca-rotation.json"
	edit := func(change func(rot *caRotation)) func(*testing.T, *rotationCase) {
		return func(t *testing.T, c *rotationCase) {
			t.Helper()
			change(c.rot)
			if err := c.files().write(c.rot); err != nil {
				t.Fatal(err)
			}
		}
	}
	remove := func(name string) func(*testing.T, *rotationCase) {
		return func(t *testing.T, c *rotationCase) {
			t.Helper()
			if err := os.Remove(c.path(name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tt := range []struct {
		name string
		set  func(*testing.T, *rotationCase)
		want []string // with a ! what the error does not say
	}{
		{"broken JSON", func(t *testing.T, c *rotationCase) {
			writeFiles(t, c.plan.BaseDir(), map[string]string{stateFile: `{"step":`})
		},
			[]string{"ca-rotation.json, ", "norca-ca-next-key.pem", "restore", "move them away"}},
		{"an empty file", func(t *testing.T, c *rotationCase) { writeFiles(t, c.plan.BaseDir(), map[string]string{stateFile: ""}) },
			[]string{"ca-rotation.json, ", "norca-ca-next-key.pem", "restore", "move them away"}},
		{"a state without a version", edit(func(rot *caRotation) { rot.Version = 0 }), []string{"ca-rotation.json, ", "version", "restore"}},
		{"a newer version", edit(func(rot *caRotation) { rot.Version = 2 }), []string{"ca-rotation.json", "version 2", "newer", "!move them away"}},
		{"a newer version with other fields", func(t *testing.T, c *rotationCase) {
			writeFiles(t, c.plan.BaseDir(), map[string]string{stateFile: `{"version": 2, "step": 3}`})
		}, []string{"ca-rotation.json", "version 2", "newer", "!move them away"}},
		{"another step", edit(func(rot *caRotation) { rot.Step = "again" }), []string{"ca-rotation.json", "again", "newer", "!move them away"}},
		{"another old CA", edit(func(rot *caRotation) { rot.OldPEM = other.CertPEM }), []string{"ca-rotation.json", "old CA", "restore"}},
		{"another next CA", edit(func(rot *caRotation) { rot.Next = rot.Old }), []string{"ca-rotation.json", "next CA", "restore"}},
		{"no next CA", edit(func(rot *caRotation) { rot.NextPEM = nil }), []string{"ca-rotation.json", "next CA", "restore"}},
		{"the state is lost", remove(stateFile), []string{"ca-rotation.json", "norca-ca-next.pem, ", "norca-ca-next-key.pem", "restore", "your own", "move them away"}},
		{"only the key is left", func(t *testing.T, c *rotationCase) {
			remove(stateFile)(t, c)
			remove("certs/norca-ca-next.pem")(t, c)
		}, []string{"ca-rotation.json", "norca-ca-next-key.pem", "restore", "!norca-ca-next.pem"}},
		{"only the certificate is left", func(t *testing.T, c *rotationCase) {
			remove(stateFile)(t, c)
			remove("certs/norca-ca-next-key.pem")(t, c)
		}, []string{"ca-rotation.json", "norca-ca-next.pem", "restore", "!norca-ca-next-key.pem"}},
		{"another CA in certs", func(t *testing.T, c *rotationCase) {
			writeFiles(t, c.plan.BaseDir(), map[string]string{"certs/norca-ca.pem": string(other.CertPEM)})
		}, []string{"norca-ca.pem", "ca-rotation.json", describeCA(other.Certificate)}},
		{"another CA behind the one of the rotation", func(t *testing.T, c *rotationCase) {
			writeFiles(t, c.plan.BaseDir(), map[string]string{"certs/norca-ca.pem": string(c.old.CertPEM) + string(other.CertPEM)})
		}, []string{"norca-ca.pem", "ca-rotation.json", describeCA(other.Certificate)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newRotationCase(t, nil, false).at(t, caTrust)
			tt.set(t, c)
			before := dirTree(t, c.plan.BaseDir())
			for name, f := range map[string]caRotationFiles{"apply": c.files(), "plan": c.reader()} {
				rot, err := f.read()
				if err == nil {
					t.Fatalf("%s: got %+v", name, rot)
				}
				for _, w := range tt.want {
					if text, not := strings.CutPrefix(w, "!"); strings.Contains(err.Error(), text) == not {
						t.Errorf("%s: %v\nwants %q", name, err, w)
					}
				}
			}
			sameTree(t, before, dirTree(t, c.plan.BaseDir()))
		})
	}
}

// Nobody knows which CA is in a file that cannot be read now, so the plan does not count as one
// with another CA.
func TestCARotationFiles_PlanCACannotBeRead(t *testing.T) {
	for _, tt := range []struct {
		configured bool
		cert       string
	}{{false, "certs/norca-ca.pem"}, {true, ownCACert}} {
		c := newRotationCase(t, nil, tt.configured).at(t, caTrust)
		if err := os.Remove(c.path(tt.cert)); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(c.path(tt.cert), 0o700); err != nil {
			t.Fatal(err)
		}
		before := dirTree(t, c.plan.BaseDir())
		for name, f := range map[string]caRotationFiles{"apply": c.files(), "plan": c.reader()} {
			if rot, err := f.read(); err == nil || !strings.Contains(err.Error(), c.path(tt.cert)) {
				t.Errorf("%s, configured %t: got %+v, %v", name, tt.configured, rot, err)
			}
		}
		sameTree(t, before, dirTree(t, c.plan.BaseDir()))
	}
}

// What can be made again from the state is made again.
func TestCARotationFiles_ReadRepairs(t *testing.T) {
	for _, step := range []caStep{caPrepared, caTrust, caIssue, caDrop, caCancel} {
		for name, set := range map[string]func(t *testing.T, c *rotationCase){
			"no certificates": func(t *testing.T, c *rotationCase) {
				for _, name := range []string{"norca-ca.pem", "norca-ca-next.pem"} {
					if err := os.Remove(c.path("certs/" + name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
						t.Fatal(err)
					}
				}
			},
			"an empty file": func(t *testing.T, c *rotationCase) {
				writeFiles(t, c.plan.BaseDir(), map[string]string{"certs/norca-ca.pem": ""})
			},
			"the CAs of another step": func(t *testing.T, c *rotationCase) {
				writeFiles(t, c.plan.BaseDir(), map[string]string{"certs/norca-ca.pem": string(c.next.CertPEM) + string(c.old.CertPEM)})
			},
		} {
			t.Run(string(step)+": "+name, func(t *testing.T) {
				c := newRotationCase(t, nil, false).at(t, step)
				set(t, c)
				if _, err := c.files().read(); err != nil {
					t.Fatal(err)
				}
				c.settled(t, step, false)
			})
		}
	}
}

// Which plans the rotation is about, and which of them name the CA at the wrong time.
func TestCARotationFiles_OfThePlan(t *testing.T) {
	const early, late = "prepared trust cancel", "drop"
	for _, tt := range []struct {
		name       string
		configured bool // the rotation is of a CA that a plan names
		cert, key  string
		refused    string // steps
		other      bool   // the plan has another CA
		want       string // in the error
	}{
		{name: "the CA of the deployer", refused: ""},
		{name: "a plan that names the CA of the deployer", cert: "certs/norca-ca.pem", key: "certs/norca-ca-key.pem",
			refused: "prepared trust issue drop cancel", want: "ca_cert_path"},
		{name: "a plan that names another CA", cert: "own/other.pem", key: "own/other-key.pem", other: true},
		{name: "a plan whose CA is not there", cert: "own/none.pem", key: "own/none.pem", other: true},
		{name: "the old CA of the user", configured: true, cert: ownCACert, key: ownCAKey, refused: late, want: "ca_cert_path"},
		{name: "the next CA of the user", configured: true, cert: nextCACert, key: nextCAKey, refused: early, want: "ca_cert_path"},
		{name: "another CA of the user", configured: true, cert: "own/other.pem", key: "own/other-key.pem", other: true},
		{name: "no CA in certs", configured: true, other: true},
		{name: "a copy in certs", configured: true, cert: "", refused: "prepared trust issue drop cancel", want: "ca_cert_path"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			other, err := pki.NewCA("other", 1, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, step := range []caStep{caPrepared, caTrust, caIssue, caDrop, caCancel} {
				c := newRotationCase(t, nil, tt.configured).at(t, step)
				writeFiles(t, c.plan.BaseDir(), map[string]string{"own/other.pem": string(other.CertPEM), "own/other-key.pem": string(other.KeyPEM)})
				if tt.name == "a copy in certs" {
					writeFiles(t, c.plan.BaseDir(), map[string]string{"certs/norca-ca.pem": string(c.old.CertPEM)})
				}
				c.nameCA(tt.cert, tt.key)
				before := dirTree(t, c.plan.BaseDir())
				rot, err := c.files().read()
				if slices.Contains(strings.Fields(tt.refused), string(step)) {
					if err == nil || !strings.Contains(err.Error(), tt.want) {
						t.Errorf("%s: got %v", step, err)
					}
				} else if err != nil || rot.other != tt.other {
					t.Errorf("%s: %v, other %t", step, err, rot != nil && rot.other)
				}
				sameTree(t, before, dirTree(t, c.plan.BaseDir()))
			}
		})
	}
}

// The rotation ends after the last step, and only then.
func TestCARotationFiles_End(t *testing.T) {
	for _, step := range []caStep{caPrepared, caTrust, caIssue, caDrop, caCancel} {
		c := newRotationCase(t, nil, false).at(t, step)
		err := c.files().end(c.rot)
		if last := step == caDrop || step == caCancel; last != (err == nil) {
			t.Errorf("%s: %v", step, err)
		} else if last {
			if rot, err := c.files().read(); rot != nil || err != nil {
				t.Errorf("%s: %+v, %v", step, rot, err)
			}
		}
	}
}

// The state keeps how the rotation began, and begins with its version.
func TestCARotation_JSON(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caTrust)
	c.rot.Immediately, c.rot.LostKey = true, true
	if err := c.files().write(c.rot); err != nil {
		t.Fatal(err)
	}
	rot, err := c.reader().read()
	if err != nil {
		t.Fatal(err)
	}
	if !rot.Immediately || !rot.LostKey || !rot.StartedAt.Equal(c.rot.StartedAt) {
		t.Errorf("got %+v", rot)
	}
	text := readFile(t, c.path("certs/ca-rotation.json"))
	if strings.Contains(text, "PRIVATE") {
		t.Error("the state has a key")
	}
	if !strings.HasPrefix(text, "{\n  \"version\": 1,\n") {
		t.Errorf("the state does not begin with its version: %.40s", text)
	}
}

// The files of a run that only reads refuse every change, whoever asks for it.
func TestCARotationFiles_ReadOnly(t *testing.T) {
	for _, step := range []caStep{caPrepared, caDrop} {
		c := newRotationCase(t, testVault(t), false).at(t, step)
		if err := os.Remove(c.path("certs/norca-ca.pem")); err != nil { // there is something to repair
			t.Fatal(err)
		}
		before := dirTree(t, c.plan.BaseDir())
		f := c.reader()
		for name, change := range map[string]func(rot *caRotation) error{
			"prepare": func(rot *caRotation) error { return f.prepare(rot, c.next.KeyPEM) },
			"write":   f.write, "settle": f.settle, "cancel": func(rot *caRotation) error { return f.cancel(rot, false) }, "end": f.end,
			"advance": func(rot *caRotation) error { return f.advance(rot, caTrust) },
			"rename":  func(*caRotation) error { return f.moveOver(f.key, f.nextKey) },
			"remove":  func(*caRotation) error { return f.removeOwn(f.key) },
			"lock": func(*caRotation) error {
				_, err := f.lock()
				return err
			},
		} {
			rot := *c.rot
			err := change(&rot)
			if possible := step == caPrepared && name != "end" || step == caDrop && name != "advance" && name != "cancel"; possible && !errors.Is(err, state.ErrReadOnly) {
				t.Errorf("%s at the step %s: %v", name, step, err)
			}
			if err == nil || rot.Step != step {
				t.Errorf("%s at the step %s: error %v, the step is %s now", name, step, err, rot.Step)
			}
		}
		sameTree(t, before, dirTree(t, c.plan.BaseDir()))
	}
}

// Two runs do not change a rotation at the same time.
func TestCARotationFiles_Lock(t *testing.T) {
	c := newRotationCase(t, nil, true) // certs/ does not exist
	unlock, err := c.files().lock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.files().lock(); !errors.Is(err, errFileLocked) || !strings.Contains(err.Error(), "another run") {
		t.Errorf("a second run: %v", err)
	}
	unlock()
	unlock, err = c.files().lock()
	if err != nil {
		t.Fatalf("after the first run: %v", err)
	}
	unlock()
}

// A lock that cannot be made is not one that another run has, and waiting does not help.
func TestCARotationFiles_LockCannotBeMade(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caPrepared)
	path := c.path("certs/ca-rotation.lock")
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil { // no file can have this name now
		t.Fatal(err)
	}
	_, err := c.files().lock()
	if err == nil || errors.Is(err, errFileLocked) {
		t.Fatalf("got %v", err)
	}
	for _, w := range []string{path, "rights", "network drive", "local disk"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("%v\nwants %q", err, w)
		}
	}
}

const lockHolder = "NORCA_DEPLOYER_TEST_LOCK"

// The lock of a run that was killed is free: nobody has to remove a file.
func TestLockFile_OfAKilledProcess(t *testing.T) {
	const name = "test.lock"
	if os.Getenv(lockHolder) != "" {
		if _, err := lockFile(name, false); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		fmt.Println("locked")
		select {} // until the test kills it
	}
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLockFile_OfAKilledProcess$")
	cmd.Dir, cmd.Env = dir, append(os.Environ(), lockHolder+"=1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if _, lockErr := lockFile(path, false); strings.TrimSpace(line) != "locked" || err != nil || !errors.Is(lockErr, errFileLocked) {
		t.Errorf("the process says %q (%v), and the lock is %v", line, err, lockErr)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	// Windows can take a moment to free it.
	for end := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
		unlock, err := lockFile(path, false)
		if err == nil {
			unlock()
			return
		}
		if time.Now().After(end) {
			t.Fatal(err)
		}
	}
}

func TestPEMCertificates(t *testing.T) {
	a, err := pki.NewCA("a", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := pki.NewCA("b", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	broken := "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"
	got := pemCertificates(bytes.Join([][]byte{[]byte("text\n"), a.KeyPEM, []byte(broken), a.CertPEM, b.CertPEM}, nil))
	if !slices.EqualFunc(got, []*x509.Certificate{a.Certificate, b.Certificate}, (*x509.Certificate).Equal) {
		t.Errorf("%d certificates", len(got))
	}
	if got := pemCertificates([]byte("no certificate")); got != nil {
		t.Errorf("%d certificates", len(got))
	}
}
