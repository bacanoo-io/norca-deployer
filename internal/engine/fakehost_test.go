// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/artifacts"
	"github.com/bacanoo-io/norca-deployer/internal/backupstore"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/programs/programstest"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A fake Linux node for the tests that run prepareNode whole (the
// equivalence check, the shell portability check). The fake host keeps the
// files written to it, answers sha256sum and mv on them, answers the
// package queries with the versions of the plan, and answers the checks of
// the steps (commands that start with "# check:") with "not done" on the
// first run and "done" on the second, so that the changes they guard are
// recorded too; the conditions of When are false.

// equivHost is a fake Linux node that records what is done to it.
type equivHost struct {
	// mu guards the files and what is recorded. An answer of a test runs without
	// it, as it may wait. After an abort a command that was left behind can still
	// run, so such an answer uses file, remove, rename and record.
	mu     sync.Mutex
	events []string
	files  map[string][]byte
	modes  map[string]os.FileMode
	// debs maps the base name of a local package file to its fields.
	debs map[string][2]string
	// versions are the installed versions dpkg-query reports.
	versions map[string]string
	// fresh fails the checks of the steps.
	fresh bool
	probe string
	// closed counts the calls of Close.
	closed atomic.Int32
	// windows: the node has PowerShell and no POSIX shell (refuses).
	windows bool
	// cmds are the commands as they were run.
	cmds []string
	// programs, when set, answers the commands of the programs.
	programs *programstest.Node
	// fail, when set, fails the commands that have it.
	fail string
	// norcaDirs and norcaDirsErr answer the commands that give the directories
	// of a Windows node their rights.
	norcaDirs    string
	norcaDirsErr error
}

func equivDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (h *equivHost) log(format string, args ...any) {
	h.events = append(h.events, fmt.Sprintf(format, args...))
}

// file is the content of a file.
func (h *equivHost) file(p string) ([]byte, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	data, ok := h.files[p]
	return data, ok
}

func (h *equivHost) remove(p string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.files, p)
}

// rename gives a file another name, if it is there.
func (h *equivHost) rename(from, to string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.renameLocked(from, to)
}

func (h *equivHost) renameLocked(from, to string) {
	if data, ok := h.files[from]; ok {
		h.files[to], h.modes[to] = data, h.modes[from]
		delete(h.files, from)
	}
}

// record notes a command that a test answers.
func (h *equivHost) record(cmd string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cmds = append(h.cmds, cmd)
}

// unquote splits the shell words of a simple command (single quotes only).
func unquote(s string) []string {
	var words []string
	var cur strings.Builder
	in, started := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'':
			in = !in
			started = true
		case !in && (c == ' ' || c == '\t'):
			if started {
				words = append(words, cur.String())
				cur.Reset()
				started = false
			}
		case !in && c == '\\' && i+1 < len(s):
			i++
			cur.WriteByte(s[i])
			started = true
		default:
			cur.WriteByte(c)
			started = true
		}
	}
	if started {
		words = append(words, cur.String())
	}
	return words
}

// windowsCommandRe finds the PowerShell texts that the deployer sends to a
// Windows node. A test that needs another one adds it here.
var windowsCommandRe = regexp.MustCompile(`^(\$ErrorActionPreference='Stop';|\$svc = Get-Service |\(Get-Service |(Stop|Start)-Service |Remove-Item |Get-ChildItem |if \(Test-Path |\$env:NORCA_|echo '[\w ]+'$|'client ' \+ \(Get-Content |"norca-name [^;]+; "norca-time [^;]+; & '[^']+\\norca\.exe' version$)`)

// asked says whether a command is a question to which a node says "norca yes".
func asked(cmd string) bool {
	return strings.HasPrefix(cmd, "if {\n") || cmd == "echo 'norca yes'"
}

// refuses is the error of a Windows node for a command that is no PowerShell.
func (h *equivHost) refuses(cmd string) error {
	if !h.windows || windowsCommandRe.MatchString(cmd) {
		return nil
	}
	return fmt.Errorf("exit status 1: ParserError: a Windows node was sent %q", cmd)
}

func (h *equivHost) ExecuteCommand(cmd string) (string, error) {
	if err := h.refuses(cmd); err != nil {
		return err.Error(), err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cmds = append(h.cmds, cmd)
	h.log("$ %s", strings.ReplaceAll(cmd, "\n", "\n  "))
	if h.fail != "" && strings.Contains(cmd, h.fail) {
		return "", fmt.Errorf("exit status 1")
	}
	if h.programs != nil {
		if out, err, ok := h.programs.Execute(cmd); ok {
			return out, err
		}
	}
	switch {
	case cmd == "echo 'norca yes'":
		return "norca yes\n", nil
	case strings.Contains(cmd, "\nservice_account '"):
		return "service SYSTEM\r\n", nil
	case strings.Contains(cmd, "\nown_dir '"):
		return h.norcaDirs, h.norcaDirsErr
	case strings.HasPrefix(cmd, "# check:"):
		if h.fresh {
			return "norca-step no\n", nil
		}
		return "norca-step yes\n", nil
	case strings.HasPrefix(cmd, "# when:"):
		return "norca-step no\n", nil
	case strings.Contains(cmd, "/etc/group") && strings.Contains(cmd, "echo user yes"):
		return "user yes\ngroup yes\n", nil // the accounts of QEMU
	case h.probe != "" && strings.Contains(cmd, "/etc/os-release"):
		return h.probe, nil
	case strings.HasPrefix(cmd, "[ -d /run/systemd/system ]") && strings.Contains(h.probe, "\n/run/openrc\n"):
		// An OpenRC node has no systemd.
		return "", fmt.Errorf("exit status 1")
	case strings.HasPrefix(cmd, "sha256sum "):
		w := unquote(strings.TrimSuffix(cmd, " 2>/dev/null"))
		if len(w) == 2 {
			if data, ok := h.files[w[1]]; ok {
				return equivDigest(data) + "  " + w[1] + "\n", nil
			}
		}
		return "", nil
	case strings.HasPrefix(cmd, "mv -f "):
		w := unquote(cmd)
		if len(w) == 4 {
			h.renameLocked(w[2], w[3])
		}
		return "", nil
	case strings.HasPrefix(cmd, "rm -f ") && len(unquote(cmd)) == 3:
		delete(h.files, unquote(cmd)[2])
		return "", nil
	case strings.HasPrefix(cmd, "{ [ -e ") && strings.Contains(cmd, "|| cp -p "): // putAside
		w := unquote(cmd[strings.Index(cmd, "cp -p "):])
		from, to := w[2], strings.TrimSuffix(w[3], ";")
		if _, there := h.files[to]; !there {
			h.files[to], h.modes[to] = h.files[from], h.modes[from]
		}
		if strings.Contains(cmd, "chmod 600 ") {
			h.modes[to] = 0o600
		}
		return "", nil
	case strings.HasPrefix(cmd, "for f in ") && strings.HasSuffix(cmd, "'; } || continue; printf '%s\\n' \"$f\"; done; true"):
		return h.writtenFiles(), nil
	case strings.HasPrefix(cmd, "dpkg-deb -f "):
		w := unquote(cmd)
		if f, ok := h.debs[path.Base(w[2])]; ok {
			return "Package: " + f[0] + "\nVersion: " + f[1] + "\n", nil
		}
		return "", fmt.Errorf("not a .deb")
	case strings.HasPrefix(cmd, "dpkg-query -W "):
		var b strings.Builder
		for _, name := range unquote(cmd)[3:] {
			if v, ok := h.versions[name]; ok {
				fmt.Fprintf(&b, "%s %s\n", name, v)
			}
		}
		return b.String(), nil
	}
	return "", nil
}

// writtenFiles answers writtenBackupFiles for a Linux node.
func (h *equivHost) writtenFiles() string {
	var b strings.Builder
	for _, p := range slices.Sorted(maps.Keys(h.files)) {
		name := path.Base(p)
		first, _, _ := strings.Cut(string(h.files[p]), "\n")
		if ok, _ := path.Match(backupCAFiles, name); (ok || name == backupCredentialsFile) && strings.Contains(first, backupstore.WrittenMark) {
			b.WriteString(p + "\n")
		}
	}
	return b.String()
}

func (h *equivHost) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	data, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.files[dest], h.modes[dest] = data, mode
	h.log("> write %s %04o %d bytes sha256 %s", dest, mode.Perm(), len(data), equivDigest(data)[:16])
	return nil
}

func (h *equivHost) ReadFile(p string) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	data, ok := h.files[p]
	if !ok {
		return nil, os.ErrNotExist
	}
	return data, nil
}

func (h *equivHost) FileExists(p string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.files[p]
	return ok, nil
}

func (h *equivHost) MkdirAll(p string, mode os.FileMode) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.log("> mkdir %s %04o", p, mode.Perm())
	return nil
}

func (h *equivHost) Close() error {
	h.closed.Add(1)
	return nil
}

// equivArtifacts makes a fake norca binary and CNI archive and points the
// release and the CNI plugins of a plan that would download them there.
func equivArtifacts(t *testing.T, plan *config.DeploymentPlan) {
	t.Helper()
	dir := t.TempDir()
	switch plan.Release.Source {
	case config.ReleaseOfficial, config.ReleaseCustomURL:
		bin := filepath.Join(dir, "norca")
		if err := os.WriteFile(bin, []byte("fake norca binary\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		plan.Release.Source, plan.Release.LocalBinaryPath, plan.Release.ChecksumSHA256 = config.ReleaseLocalPath, bin, ""
		plan.Release.ChecksumsSHA256 = nil
	}
	if c := plan.CNI; c != nil && c.Install != nil && *c.Install && c.Source != config.ReleaseLocalPath {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		_ = tw.WriteHeader(&tar.Header{Name: "bridge", Mode: 0o755, Size: 4})
		_, _ = tw.Write([]byte("fake"))
		_ = tw.Close()
		_ = gz.Close()
		tgz := filepath.Join(dir, "cni.tgz")
		if err := os.WriteFile(tgz, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		c.Source, c.LocalArchivePath, c.ChecksumSHA256, c.ChecksumsSHA256 = config.ReleaseLocalPath, tgz, "", nil
	}
}

// equivPackages returns the local package files (base name -> name,
// version) and the versions dpkg-query reports for the host packages of a
// plan.
func equivPackages(plan *config.DeploymentPlan, arch string) (map[string][2]string, map[string]string) {
	debs, versions := map[string][2]string{}, map[string]string{}
	for _, p := range equivHostPackages(plan) {
		v := p.Version
		if v == "" {
			v = "1.0-1"
		}
		versions[p.Name] = v
		if p.File != "" {
			debs[filepath.Base(plan.DebFile(&p, arch))] = [2]string{p.Name, v}
		}
	}
	return debs, versions
}

// equivProbe is what the facts probe reads on a Debian 12 node; empty
// before the probe exists.
var equivProbe = debianProbe

// recordPlan provisions every node of a plan twice on a fake host (fresh,
// then again after a healthy restart of the agent) and returns the transcript (the commands and the file writes
// of prepareNode in order, and the files of each node) and the commands of
// the Linux nodes.
func recordPlan(t *testing.T, file string) (string, []string) {
	t.Helper()
	plan, err := config.LoadFromFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return recordPlanWith(t, plan, equivProbe)
}

// recordPlanWith is recordPlan for a loaded plan on nodes that answer the
// probe of the facts with probe.
func recordPlanWith(t *testing.T, plan *config.DeploymentPlan, probe string) (string, []string) {
	t.Helper()
	equivArtifacts(t, plan)
	r := NewRunner(plan, nil)
	r.artifacts = artifacts.NewResolver(plan, t.TempDir())
	r.gossipKey = "Z2t0ZXN0a2V5Z2t0ZXN0a2V5Z2t0ZXN0a2V5Z2t0ZXM="
	var b strings.Builder
	var cmds []string
	nodes := append(r.targets(plan.Inventory.Masters, true), r.targets(plan.Inventory.Clients, false)...)
	for _, tg := range nodes {
		debs, versions := equivPackages(plan, tg.node.Arch)
		h := &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}, debs: debs, versions: versions,
			probe: probe}
		var links []string
		for _, c := range plan.StorageOf(tg.node, tg.isMaster) {
			links = append(links, strings.TrimPrefix(c.Device, byID))
		}
		conn := diskConn{h, newFakeDisks(h, links...)}
		r.connect = func(*config.NodeConfig) (connector.Connector, error) { return conn, nil }
		for run := 1; run <= 2; run++ {
			h.fresh = run == 1
			h.events = nil
			t2 := &target{node: tg.node, isMaster: tg.isMaster, paths: tg.paths}
			err := r.openTarget(t2)
			if err == nil && len(links) > 0 {
				err = r.readStorage(t2)
			}
			if err == nil {
				err = r.checkStorage([]*target{t2})
			}
			if err == nil {
				err = r.prepareNode(t2)
			}
			fmt.Fprintf(&b, "== node %s (%s) run %d: changed %t, error %v\n", tg.node.Host, roleOf(tg.isMaster), run, t2.changed, err)
			for _, e := range h.events {
				b.WriteString(e + "\n")
			}
			// The agent is restarted and healthy between the two runs.
			r.restartDone(t2)
		}
		if !tg.isWindows() {
			cmds = append(cmds, h.cmds...)
		}
		var paths []string
		for p := range h.files {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		fmt.Fprintf(&b, "== node %s files\n", tg.node.Host)
		for _, p := range paths {
			fmt.Fprintf(&b, "%s %04o sha256 %s\n", p, h.modes[p].Perm(), equivDigest(h.files[p])[:16])
		}
	}
	return b.String(), cmds
}

// equivHostPackages are the packages of the plan, of every package manager.
func equivHostPackages(plan *config.DeploymentPlan) []config.HostPackage {
	if apt := plan.AptPackages(); apt != nil {
		return apt.Install
	}
	return nil
}
