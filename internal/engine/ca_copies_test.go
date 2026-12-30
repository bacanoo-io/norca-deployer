// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

// copyHost is a machine outside the plan. It understands the scripts of remoteFiles, which other
// tests run in real shells.
type copyHost struct {
	*previewHost

	// services are those that the machine has, and restarts those that restarted, in this order.
	services, restarts []string
	// broken: a restart fails.
	broken bool
	// calls is how many commands it got.
	calls int
	// swaps is how many times it got the pair of the operator, and full lets it fail.
	swaps int
	full  bool
	// cleaned are the files of which a run removed the leftovers.
	cleaned []string
	// young: these leftovers are too new to be removed.
	young bool
	// wide is a file that others can read.
	wide string
	// links lead from a path to a file.
	links map[string]string
	// linkBy is who can change these links.
	linkBy string
}

const copiedCA = "/etc/prometheus/norca-ca.pem"

var (
	remoteFileRe = regexp.MustCompile(`^norca_file='([^']*)'\n`)
	remoteVarRe  = regexp.MustCompile(`(?m)^norca_([a-z_]+)='([^']*)'$`)
	remoteCallRe = regexp.MustCompile(`(?m)^norca_(copy|clean) '([^']*)' (?:'[^']*' )?'([^']*)'$`)
	remoteLeftRe = regexp.MustCompile(`\.norca-[0-9a-f]{16}$`)
)

// remoteUpload is the directory of the uploads of the test.
const remoteUpload = "/tmp/norca-send-ca.abcdef"

func (h *copyHost) leftOf(path string) (out string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for name := range h.files {
		if strings.HasPrefix(name, path+".norca-") && remoteLeftRe.MatchString(name) {
			out += "norca-left " + name + "\n"
		}
	}
	return out
}

func (h *copyHost) answer(cmd string) (string, error, bool) {
	h.calls++
	m := remoteFileRe.FindStringSubmatch(cmd)
	switch {
	case m != nil:
		out := "norca-is new\nnorca-me 0\nnorca-owner 1001\n"
		if to := h.links[m[1]]; to != "" {
			out = "norca-link " + m[1] + "\nnorca-by " + cmp.Or(h.linkBy, "0") + "\nnorca-is link\nnorca-at " + to + "\n" + out
			m[1] = to
		}
		if _, ok := h.file(m[1]); ok {
			out = strings.Replace(out, "norca-is new", "norca-is file", 1)
		}
		if _, ok := h.file(m[1] + openSuffix); ok {
			out += "norca-is open\n"
		}
		if h.wide != "" && h.wide == m[1] {
			out += "norca-reader any\n"
		}
		return out + h.leftOf(m[1]), nil, true
	case strings.HasPrefix(cmd, "umask 077\nnorca_dir=$(mktemp -d '/tmp/norca-send-ca.XXXXXX')"):
		return "norca-up " + remoteUpload + "\n", nil, true
	case strings.HasPrefix(cmd, safePosix):
		v := map[string]string{}
		for _, m := range remoteVarRe.FindAllStringSubmatch(cmd, -1) {
			v[m[1]] = m[2]
		}
		if v["kept"] != "" {
			return h.swap(v)
		}
		for _, m := range remoteCallRe.FindAllStringSubmatch(cmd, -1) {
			data, _ := h.file(m[2] + "/" + m[3])
			h.mu.Lock()
			h.files[m[2]+"/"+m[3]+keptSuffix] = data
			h.mu.Unlock()
		}
		if v["up"] != "" {
			return h.write(v)
		}
		return "", nil, true
	case strings.HasPrefix(cmd, "norca_temp='"):
		out := ""
		for _, m := range remoteCallRe.FindAllStringSubmatch(cmd, -1) {
			path := m[2] + "/" + m[3]
			h.cleaned = append(h.cleaned, path)
			if !h.young {
				for line := range strings.Lines(h.leftOf(path)) {
					h.remove(strings.TrimSpace(strings.TrimPrefix(line, "norca-left ")))
				}
			}
			out += h.leftOf(path)
		}
		return out + "norca-end\n", nil, true
	case strings.HasPrefix(cmd, "rm -rf '"+remoteUpload+"'"):
		h.dropUpload()
		return "", nil, true
	case strings.HasPrefix(cmd, "rm -f "):
		h.remove(unquote(cmd)[2])
		return "", nil, true
	case strings.HasPrefix(cmd, "if {\nsystemctl cat -- "):
		if slices.Contains(h.services, unquote(strings.Split(cmd, "\n")[1])[3]) {
			return "norca yes\n", nil, true
		}
		return "norca no\n", nil, true
	case strings.HasPrefix(cmd, "systemctl try-restart -- "):
		if h.broken {
			return "Job failed", errors.New("exit status 1"), true
		}
		h.restarts = append(h.restarts, unquote(cmd)[3])
		return "", nil, true
	}
	return "", nil, false
}

func (h *copyHost) dropUpload() {
	h.mu.Lock()
	defer h.mu.Unlock()
	maps.DeleteFunc(h.files, func(name string, _ []byte) bool { return strings.HasPrefix(name, remoteUpload+"/") })
}

func (h *copyHost) setMark(v map[string]string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if v["mark"] != "" {
		h.files[v["mark_dir"]+"/"+v["mark"]] = []byte(v["seen"])
	}
}

// write does what the script of replace does. TestRemoteFiles_Replace runs the script itself.
func (h *copyHost) write(v map[string]string) (string, error, bool) {
	defer h.dropUpload()
	path := v["dir"] + "/" + v["name"]
	now, there := h.file(path)
	if was, read := h.file(remoteUpload + "/was"); there != (v["there"] == "yes") || read && !bytes.Equal(was, now) {
		return "somebody changed the file since it was read", errors.New("exit status 1"), true
	}
	h.rename(remoteUpload+"/new", path)
	h.setMark(v)
	return "", nil, true
}

// swap does what the script for the pair of the operator does. TestWritePair runs the script itself.
func (h *copyHost) swap(v map[string]string) (string, error, bool) {
	defer h.dropUpload()
	h.swaps++
	if h.full {
		return "mv: no space left on device", errors.New("exit status 1"), true
	}
	cert, key := v["dir"]+"/"+v["cert"], v["dir"]+"/"+v["key"]
	h.rename(remoteUpload+"/key", key)
	h.rename(remoteUpload+"/cert", cert)
	h.setMark(v)
	h.remove(key + keptSuffix)
	h.remove(cert + keptSuffix)
	return "", nil, true
}

// put gives the machine a file with these CAs.
func (h *copyHost) put(path string, cas ...*pki.CertificateAuthority) {
	var data []byte
	for _, ca := range cas {
		data = append(data, ca.CertPEM...)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.files[path] = data
}

// copyTo puts a machine with a Prometheus into the plan.
func (c *caCluster) copyTo(name, address string) *copyHost {
	h := c.machine(address)
	h.services = []string{"prometheus"}
	c.name(config.CACopyConfig{Name: name, Address: address, Path: copiedCA, Restart: "prometheus"})
	return h
}

func (c *caCluster) machine(address string) *copyHost {
	h := &copyHost{previewHost: newPreviewHost(c.plan, "amd64", debianProbe)}
	h.previewHost.answer = h.answer
	c.hosts[address] = h.previewHost
	return h
}

func (c *caCluster) name(m config.CACopyConfig) {
	if c.plan.Security.PKI == nil {
		c.plan.Security.PKI = &config.PKIConfig{}
	}
	m.Connection = config.ConnectionConfig{SSHUser: "ops", SSHKeyPath: "~/.ssh/id"}
	c.plan.Security.PKI.CACopies = append(c.plan.Security.PKI.CACopies, m)
}

// now is the CA of the cluster, without its key.
func (c *caCluster) now() *pki.CertificateAuthority {
	c.t.Helper()
	data := c.disk("certs/norca-ca.pem")
	return &pki.CertificateAuthority{CertPEM: data, Certificate: pemCertificates(data)[0]}
}

// disk is a file of the directory of the plan.
func (c *caCluster) disk(name string) []byte {
	c.t.Helper()
	data, err := os.ReadFile(filepath.Join(c.plan.BaseDir(), filepath.FromSlash(name)))
	if err != nil {
		c.t.Fatal(err)
	}
	return data
}

func (c *caCluster) send(to ...config.CACopyConfig) (*CACopies, string, error) {
	c.t.Helper()
	r, out := c.newRun()
	res, err := r.SendCA(c.t.Context(), to)
	return res, out.String(), err
}

func (c *caCluster) show(to ...config.CACopyConfig) (*CACopies, error) {
	c.t.Helper()
	r, out := c.newRun()
	res, err := r.ShowCA(c.t.Context(), to)
	if out.Len() > 0 {
		c.t.Errorf("a look printed %s", out)
	}
	return res, err
}

func states(res *CACopies) string {
	if res == nil {
		return "nothing"
	}
	var list []string
	for _, m := range res.Machines {
		list = append(list, string(m.State))
	}
	return strings.Join(list, " ")
}

func (h *copyHost) wantCAs(t *testing.T, path string, want ...*pki.CertificateAuthority) {
	t.Helper()
	data, _ := h.file(path)
	got := pemCertificates(data)
	if len(got) != len(want) {
		t.Fatalf("%s has %s, want %d CAs", path, describeCAs(got), len(want))
	}
	for i, ca := range want {
		if !got[i].Equal(ca.Certificate) {
			t.Errorf("%s has %s at %d, want %s", path, describeCA(got[i]), i, describeCA(ca.Certificate))
		}
	}
}

func TestSendCA(t *testing.T) {
	c := newCACluster(t)
	other := newTestCA(t, "other")
	old, fresh := c.copyTo("monitoring", "10.0.0.50"), c.copyTo("spare", "10.0.0.51")
	old.put(copiedCA, other)
	const note = "# a note of somebody\n"
	old.files[copiedCA] = append([]byte(note), old.files[copiedCA]...)

	before := maps.Clone(old.files)
	res, err := c.show()
	if err != nil || states(res) != "behind behind" || len(res.Missing()) != 2 {
		t.Fatalf("got %s, %v", states(res), err)
	}
	if !strings.Contains(res.Machines[1].Detail, "is not there yet") || len(res.Machines[0].Notes) != 1 || !strings.Contains(res.Machines[0].Notes[0], `"other Root CA"`) {
		t.Errorf("got %+v", res.Machines)
	}
	if !maps.EqualFunc(before, old.files, slices.Equal) {
		t.Error("a look changed the machine")
	}

	res, out, err := c.send()
	if err != nil || states(res) != "new new" {
		t.Fatalf("got %s, %v\n%s", states(res), err, out)
	}
	old.wantCAs(t, copiedCA, other, c.now())
	old.wantCAs(t, copiedCA+keptSuffix, other)
	if !strings.HasPrefix(string(old.files[copiedCA]), note) || strings.Contains(out, "somebody") {
		t.Errorf("the text of the file is gone, or the output has it:\n%s", out)
	}
	fresh.wantCAs(t, copiedCA, c.now())
	if _, ok := fresh.file(copiedCA + keptSuffix); ok {
		t.Error("a file that was not there was kept")
	}
	for _, h := range []*copyHost{old, fresh} {
		if !slices.Equal(h.restarts, []string{"prometheus"}) {
			t.Errorf("the restarts are %q", h.restarts)
		}
		if _, ok := h.file(copiedCA + openSuffix); ok {
			t.Error("the restart is still open")
		}
		if h.modes[copiedCA] != 0o600 { // the script gives it the right one
			t.Errorf("the upload has the mode %o", h.modes[copiedCA])
		}
	}

	// The next run changes nothing and keeps the copy.
	res, _, err = c.send()
	if err != nil || states(res) != "has has" || len(old.restarts) != 1 {
		t.Errorf("got %s, %v and the restarts %q", states(res), err, old.restarts)
	}
	old.wantCAs(t, copiedCA+keptSuffix, other)
	if res, err := c.show(); err != nil || states(res) != "has has" || len(res.Missing()) != 0 {
		t.Errorf("got %s, %v", states(res), err)
	}
}

// Somebody changes a file while the machines before it get theirs. What was added stays.
func TestSendCA_ChangedMeanwhile(t *testing.T) {
	c := newCACluster(t)
	first, second := c.copyTo("a", "10.0.0.50"), c.copyTo("b", "10.0.0.51")
	other := newTestCA(t, "other")
	answer := first.previewHost.answer
	first.previewHost.answer = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "norca_up=") {
			second.put(copiedCA, other)
		}
		return answer(cmd)
	}
	c.mustSend("new new")
	second.wantCAs(t, copiedCA, other, c.now())
}

// What a machine has at each step of a rotation is what the nodes have.
func TestSendCA_Rotation(t *testing.T) {
	c := newCACluster(t)
	m := c.copyTo("monitoring", "10.0.0.50")
	old := c.now()
	mustSend := func(want string) {
		t.Helper()
		if res, out, err := c.send(); err != nil || states(res) != want {
			t.Fatalf("got %s, %v\n%s", states(res), err, out)
		}
	}
	mustSend("new")
	c.rotate(RotateCAOptions{})
	mustSend("has")
	c.to(caTrust)
	next := &pki.CertificateAuthority{Certificate: pemCertificates(c.disk("certs/norca-ca-next.pem"))[0]}
	mustSend("new")
	m.wantCAs(t, copiedCA, old, next)
	c.to(caIssue)
	restarts := len(m.restarts)
	mustSend("has") // only the order is another one
	if len(m.restarts) != restarts {
		t.Error("the step issue restarted a service for nothing")
	}
	if res, err := c.show(); err != nil || res.Step != string(caIssue) || len(res.CAs) != 2 {
		t.Errorf("got %+v, %v", res, err)
	}
	c.applied() // drop, and the end of the rotation
	if res, err := c.show(); err != nil || states(res) != "behind" || !strings.Contains(res.Machines[0].Detail, "still has "+describeCA(old.Certificate)) {
		t.Errorf("got %+v, %v", res, err)
	}
	mustSend("new")
	m.wantCAs(t, copiedCA, next)
}

// A machine that fails does not stop the others, and the error names it.
func TestSendCA_Fails(t *testing.T) {
	c := newCACluster(t)
	key := c.copyTo("key", "10.0.0.50")
	key.put(copiedCA, c.now())
	key.files[copiedCA] = append(key.files[copiedCA], newTestCA(t, "x").KeyPEM...)
	had := slices.Clone(key.files[copiedCA])
	c.copyTo("away", "10.0.0.51")
	c.down["10.0.0.51"] = true
	noService := c.copyTo("typo", "10.0.0.52")
	noService.services = nil
	broken := c.copyTo("broken", "10.0.0.53")
	broken.broken = true
	good := c.copyTo("good", "10.0.0.54")

	res, out, err := c.send()
	if err == nil || states(res) != "failed failed failed failed new" {
		t.Fatalf("got %s, %v\n%s", states(res), err, out)
	}
	for _, want := range []string{"4 of 5", "key (10.0.0.50", "away (10.0.0.51", "typo (", "broken ("} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error has no %q: %v", want, err)
		}
	}
	good.wantCAs(t, copiedCA, c.now())
	if !slices.Equal(had, key.files[copiedCA]) || len(key.files) != 1 {
		t.Error("a file with a key was changed")
	}
	if !strings.Contains(res.Machines[0].Detail, "stays as it is: it has a private key") {
		t.Errorf("got %q", res.Machines[0].Detail)
	}
	if len(noService.files) != 0 {
		t.Errorf("a machine without the service got files: %v", slices.Collect(maps.Keys(noService.files)))
	}
	broken.wantCAs(t, copiedCA, c.now())
	if res, err := c.show(); err != nil || res.Machines[3].State != CACopyBehind || !strings.Contains(res.Machines[3].Detail, "did not restart yet") {
		t.Errorf("got %+v, %v", res, err)
	}
	// The next run restarts the service whose file is right already, and keeps no copy of it.
	broken.broken = false
	if res, _, err := c.send(); err == nil || res.Machines[3].State != CACopyNew || len(broken.restarts) != 1 {
		t.Errorf("got %s, %v and the restarts %q", states(res), err, broken.restarts)
	}
	if _, ok := broken.file(copiedCA + keptSuffix); ok {
		t.Error("a run that only restarts kept a copy")
	}
}

func TestSendCA_To(t *testing.T) {
	c := newCACluster(t)
	listed, laptop := c.copyTo("monitoring", "10.0.0.50"), c.machine("10.0.0.61")
	to, err := config.ParseCACopyTarget("anna@10.0.0.61:/home/anna/norca-ca.pem")
	if err != nil {
		t.Fatal(err)
	}
	to.Connection.SSHKeyPath = "~/.ssh/id"
	if res, out, err := c.send(to); err != nil || states(res) != "new" || !strings.Contains(out, "[OK] anna@10.0.0.61:/home/anna/norca-ca.pem has the CA now") {
		t.Fatalf("got %s, %v\n%s", states(res), err, out)
	}
	laptop.wantCAs(t, "/home/anna/norca-ca.pem", c.now())
	if len(listed.files) != 0 {
		t.Error("the machine of the plan got the CA too")
	}
	if res, err := c.show(to); err != nil || states(res) != "has" {
		t.Errorf("got %s, %v", states(res), err)
	}
	to.Address = "10.0.0.1"
	if _, _, err := c.send(to); err == nil || !strings.Contains(err.Error(), "is the node s1 of the plan") {
		t.Errorf("got the error %v", err)
	}
}

func TestSendCA_Refuses(t *testing.T) {
	if _, _, err := newCACluster(t).send(); !errors.Is(err, errNoCopies) {
		t.Errorf("without a machine: %v", err)
	}
	t.Run("no CA yet", func(t *testing.T) {
		c := caClusterOf(t, loadPlan(t, caPlanEU))
		c.copyTo("monitoring", "10.0.0.50")
		if _, _, err := c.send(); !errors.Is(err, errNoCAYet) {
			t.Errorf("got %v", err)
		}
		if _, err := c.show(); !errors.Is(err, errNoCAYet) {
			t.Errorf("got %v", err)
		}
		if _, err := os.Stat(filepath.Join(c.plan.BaseDir(), "certs", "norca-ca.pem")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the command made a CA: %v", err)
		}
	})
	t.Run("another run", func(t *testing.T) {
		c := newCACluster(t)
		m := c.copyTo("monitoring", "10.0.0.50")
		r, _ := c.newRun()
		unlock, err := r.caRotationFiles().takeLock(true)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		if _, _, err := c.send(); !errors.Is(err, errFileLocked) || m.calls != 0 {
			t.Errorf("got %v after %d calls", err, m.calls)
		}
		if _, err := c.show(); err != nil { // a look waits for nobody
			t.Error(err)
		}
	})
	t.Run("an old directory", func(t *testing.T) {
		c := newCACluster(t)
		m := c.copyTo("monitoring", "10.0.0.50")
		copied := t.TempDir()
		certs := filepath.Join(c.plan.BaseDir(), "certs")
		if err := os.CopyFS(copied, os.DirFS(certs)); err != nil {
			t.Fatal(err)
		}
		c.rotate(RotateCAOptions{})
		for range 3 {
			c.applied() // it looks at the machine during the rotation
		}
		m.calls = 0
		if err := errors.Join(os.RemoveAll(certs), os.CopyFS(certs, os.DirFS(copied))); err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.send(); err == nil || !strings.Contains(err.Error(), "another CA") || m.calls != 0 {
			t.Errorf("got %v after %d calls", err, m.calls)
		}
		// Nobody can tell when no server answers.
		for _, n := range c.plan.Inventory.Masters {
			c.down[n.Host] = true
		}
		if _, _, err := c.send(); !errors.Is(err, errNoServer) || m.calls != 0 {
			t.Errorf("got %v after %d calls", err, m.calls)
		}
		res, err := c.show()
		if err != nil || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "an old copy") {
			t.Errorf("got %+v, %v", res, err)
		}
	})
}

// An interrupt lets the machine whose turn it is end, and the error names the others.
// Until a restore is over, the first server has no state or a closed port, so no client may come to
// it. A look goes on and says so.
func TestSendCA_InARestore(t *testing.T) {
	for name, tt := range map[string]struct {
		note, own, ended string // the IDs of the restore on the server and in this directory
		want             string
	}{
		"of this directory":                  {own: "0a1b2c3d", want: "step 4 of 12 did not end"},
		"of this directory, with the note":   {note: "0a1b2c3d", own: "0a1b2c3d", want: "step 4 of 12 did not end"},
		"of another directory":               {note: "0a1b2c3d", ended: "ffffffff", want: "closed the RPC port of the server s2, and nothing here says that it is over"},
		"over, and the port is still closed": {note: "0a1b2c3d", ended: "0a1b2c3d", want: "The next apply opens it"},
		"over":                               {ended: "0a1b2c3d"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCACluster(t)
			m, edge := c.copyTo("monitoring", "10.0.0.50"), c.joins("edge-7", "10.0.0.77", edge7)
			before := maps.Clone(edge.files)
			if tt.ended != "" {
				c.endedRestoreOf(t, tt.ended)
			}
			if tt.own != "" {
				st := &state.Restore{ID: tt.own, Region: c.plan.Metadata.Region, StartedAt: time.Now(), Backup: "b1", First: "s1", Begun: stepStartFirst, Done: stepPrepare}
				if err := state.New(c.plan, c.vault).SaveRestore(st); err != nil {
					t.Fatal(err)
				}
			}
			if tt.note != "" {
				c.hosts["10.0.0.2"].files[closedPortFile] = []byte(strings.Replace(closedPortText, "0a1b2c3d", tt.note, 1))
			}
			res, err := c.show()
			if err != nil || states(res) != "behind behind" || len(res.Warnings) != min(1, len(tt.want)) || !strings.Contains(strings.Join(res.Warnings, ""), tt.want) {
				t.Errorf("the look: %+v, %v", res, err)
			}
			m.calls = 0
			_, _, err = c.send()
			if tt.want == "" {
				if err != nil {
					t.Error(err)
				}
				return
			}
			if _, ok := errors.AsType[openRestoreError](err); !ok || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "nothing was sent") {
				t.Errorf("got %v", err)
			}
			if m.calls != 0 || !edge.unchanged(before) {
				t.Errorf("a machine was asked or changed: %d calls", m.calls)
			}
		})
	}
}

func TestSendCA_Interrupt(t *testing.T) {
	c := newCACluster(t)
	first, second := c.copyTo("first", "10.0.0.50"), c.copyTo("second", "10.0.0.51")
	ctx, stop := context.WithCancel(t.Context())
	first.before = func(cmd string) {
		if strings.HasPrefix(cmd, "systemctl try-restart") {
			stop()
		}
	}
	r, _ := c.newRun()
	res, err := r.SendCA(ctx, nil)
	if !errors.Is(err, context.Canceled) || states(res) != "new left" || !strings.Contains(err.Error(), "second (") || len(second.files) != 0 {
		t.Errorf("got %s, %v and the files %v", states(res), err, second.files)
	}
}

// ShowCA needs no key: a person without the master key can look.
func TestShowCA_NoKey(t *testing.T) {
	vault, err := crypto.NewVault([]byte(strings.Repeat("a", 32)))
	if err != nil {
		t.Fatal(err)
	}
	c := caClusterOf(t, loadPlan(t, caPlanEU))
	c.vault = vault
	c.applied()
	c.copyTo("monitoring", "10.0.0.50")
	c.vault = nil
	if res, err := c.show(); err != nil || states(res) != "behind" {
		t.Errorf("got %s, %v", states(res), err)
	}
}

// The look has a limit for each answer. A service takes the time that it needs for its restart.
func TestSendCA_SlowRestart(t *testing.T) {
	old := readLimit
	readLimit = time.Second
	t.Cleanup(func() { readLimit = old })
	c := newCACluster(t)
	h := c.copyTo("monitoring", "10.0.0.50")
	h.before = func(cmd string) {
		if strings.HasPrefix(cmd, "systemctl try-restart") {
			time.Sleep(3 * readLimit / 2)
		}
	}
	if res, _, err := c.send(); err != nil || states(res) != "new" {
		t.Errorf("got %+v, %v", res, err)
	}
}

// Everything that reads the file behind a link gets the CAs too, which can be the whole machine.
func TestSendCA_NamesTheFileOfALink(t *testing.T) {
	c := newCACluster(t)
	h := c.copyTo("monitoring", "10.0.0.50")
	h.links = map[string]string{copiedCA: "/etc/ssl/certs/all.crt"}
	res, err := c.show()
	if err != nil || len(res.Machines[0].Notes) != 1 || !strings.Contains(res.Machines[0].Notes[0], "is a link to /etc/ssl/certs/all.crt") {
		t.Errorf("got %+v, %v", res, err)
	}
	// A user can change the link, and the file is one of root.
	h.put("/etc/ssl/certs/all.crt", newTestCA(t, "other"))
	h.linkBy = "0 1002"
	before := maps.Clone(h.files)
	res, _, err = c.send()
	if err == nil || states(res) != "failed" || !strings.Contains(res.Machines[0].Detail, copiedCA+" is a link, and somebody else") {
		t.Errorf("got %+v, %v", res, err)
	}
	if !maps.EqualFunc(before, h.files, bytes.Equal) {
		t.Error("the machine was changed")
	}
}
