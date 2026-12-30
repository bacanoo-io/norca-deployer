// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"

	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
)

// fakeNode is a Linux node for the tests of the commands: an SSH server of the test
// process, with files in memory. It answers the questions of the deployer as a node
// that is new, or as one that an apply set up.
type fakeNode struct {
	*sshtest.Server

	mu    sync.Mutex
	files map[string]*fakeFile
	// installed: an apply was here. running: its agent runs.
	installed, running bool
	// writes are the paths that were written, but for the private files of a call of
	// the norca program.
	writes []string
	// answer, when set, answers a command first. It runs without the lock.
	answer func(cmd string) (out string, status uint32, ok bool)
}

type fakeFile struct {
	data []byte
	mode os.FileMode // with os.ModeDir
}

// cliFileRe finds the private files of a call of the norca program.
var cliFileRe = regexp.MustCompile(`/cli-[0-9a-f]{16}\.(env|body)`)

// startFakeNode starts a node at 127.0.0.<n>.
func startFakeNode(t *testing.T, n int) *fakeNode {
	t.Helper()
	h := &fakeNode{files: map[string]*fakeFile{}}
	h.Server = sshtest.Start(t, sshtest.Options{
		Host: fmt.Sprintf("127.0.0.%d", n),
		Exec: func(cmd string, _ []byte) (string, string, uint32) {
			out, status := h.run(cmd)
			return out, "", status
		},
		Files: &sftp.Handlers{FileGet: h, FilePut: h, FileCmd: h, FileList: h},
	})
	return h
}

// shellWords are the words of a simple command.
func shellWords(cmd string) []string {
	var words []string
	for w := range strings.FieldsSeq(cmd) {
		words = append(words, strings.Trim(w, "'"))
	}
	return words
}

// fakeProbe is what the probe of the facts reads on a Debian 12 node.
const fakeProbe = `VERSION_ID="12"
VERSION_CODENAME=bookworm
ID=debian
--
x86_64
--
systemd
/run/systemd/system
--
apt-get
sudo
bash
nft
iptables
systemctl
ss
--
--
cgroup2
--
0
`

// run answers a command line.
func (h *fakeNode) run(line string) (string, uint32) {
	cmd := strings.TrimSuffix(strings.TrimPrefix(line, "sh -c '"), "'")
	cmd = strings.ReplaceAll(cmd, `'\''`, "'")
	h.mu.Lock()
	answer := h.answer
	h.mu.Unlock()
	if answer != nil {
		if out, status, ok := answer(cmd); ok {
			h.removeCallFiles(cmd)
			return out, status
		}
	}
	defer h.removeCallFiles(cmd)
	h.mu.Lock()
	defer h.mu.Unlock()
	yes := map[bool]string{true: "yes", false: "no"}[h.installed]
	header, _, _ := strings.Cut(cmd, "\n")
	what, isPreview := strings.CutPrefix(header, "# preview: ")
	switch {
	case cmd == "echo 'norca yes'":
		return "norca yes\n", 0
	case strings.HasPrefix(cmd, "if {\n"):
		return "norca " + yes + "\n", 0
	case strings.HasPrefix(cmd, "# check:"):
		return "norca-step " + yes + "\n", 0
	case strings.HasPrefix(cmd, "# when:"):
		return "norca-step no\n", 0
	case isPreview && !h.installed:
		return "open " + what + "\t\n", 0
	case isPreview:
		return "", 0
	case strings.Contains(cmd, "/etc/os-release"):
		return fakeProbe, 0
	case strings.HasPrefix(cmd, "systemctl is-active --quiet norca"):
		if !h.running {
			return "", 3
		}
	case strings.Contains(cmd, "systemctl restart norca"):
		h.running = true
	case strings.HasPrefix(cmd, "sha256sum "):
		p := shellWords(cmd)[1]
		if f := h.files[p]; f != nil {
			sum := sha256.Sum256(f.data)
			return hex.EncodeToString(sum[:]) + "  " + p + "\n", 0
		}
	case strings.HasPrefix(cmd, "mv -f "):
		if w := shellWords(cmd); h.files[w[2]] != nil {
			h.files[w[3]] = h.files[w[2]]
			delete(h.files, w[2])
		}
	case strings.HasPrefix(cmd, "rm -f "):
		delete(h.files, shellWords(cmd)[2])
	case strings.HasPrefix(cmd, "for norca_proc in /proc/"): // no agent runs
		return "norca-end\n", 0
	case strings.Contains(cmd, "/v1/agent/health"):
		return httpOK + `{"server":{"ok":true},"client":{"ok":true}}`, 0
	case strings.Contains(cmd, "'GET' '/v1/nodes?filter="):
		return httpOK + "[]", 0
	case strings.Contains(cmd, "/v1/status/leader"):
		return httpOK + `"127.0.0.1:4647"`, 0
	case strings.Contains(cmd, "/v1/status/peers"):
		return httpOK + `["127.0.0.1:4647"]`, 0
	case strings.Contains(cmd, "'GET' '/v1/regions'"):
		return httpOK + `["eu"]`, 0
	case strings.Contains(cmd, "'operator' 'api'"):
		return httpOK + "{}", 0
	}
	return "", 0
}

const httpOK = "< HTTP/1.1 200 OK\n"

// removeCallFiles does what the last part of a call of the norca program does.
func (h *fakeNode) removeCallFiles(cmd string) {
	if !strings.Contains(cmd, "'operator' 'api'") && !strings.Contains(cmd, "; . '") {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	maps.DeleteFunc(h.files, func(p string, _ *fakeFile) bool {
		return cliFileRe.MatchString(p) && strings.Contains(cmd, path.Base(p))
	})
}

func (h *fakeNode) wrote(p string) {
	if !cliFileRe.MatchString(p) {
		h.writes = append(h.writes, p)
	}
}

// content is the text of a file, "" when there is none.
func (h *fakeNode) content(p string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if f := h.files[p]; f != nil {
		return string(f.data)
	}
	return ""
}

// edit replaces a text in a file, as a person on the node would.
func (h *fakeNode) edit(t *testing.T, p, from, to string) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	f := h.files[p]
	if f == nil || !strings.Contains(string(f.data), from) {
		t.Fatalf("%s has no %q", p, from)
	}
	h.files[p] = &fakeFile{[]byte(strings.Replace(string(f.data), from, to, 1)), f.mode}
}

// put writes a file, as a person on the node would.
func (h *fakeNode) put(p, content string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.files[p] = &fakeFile{[]byte(content), 0o644}
}

// set gives the node an answer before its own ones.
func (h *fakeNode) set(answer func(cmd string) (string, uint32, bool)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.answer = answer
}

// halt ends the agent.
func (h *fakeNode) halt() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.running = false
}

// Fileread implements sftp.FileReader.
func (h *fakeNode) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f := h.files[r.Filepath]
	if f == nil {
		return nil, os.ErrNotExist
	}
	return bytes.NewReader(f.data), nil
}

// fakeWriter writes a file of a node.
type fakeWriter struct {
	h *fakeNode
	f *fakeFile
}

func (w fakeWriter) WriteAt(p []byte, off int64) (int, error) {
	w.h.mu.Lock()
	defer w.h.mu.Unlock()
	if need := int(off) + len(p); need > len(w.f.data) {
		w.f.data = append(w.f.data, make([]byte, need-len(w.f.data))...)
	}
	return copy(w.f.data[off:], p), nil
}

// Filewrite implements sftp.FileWriter.
func (h *fakeNode) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.wrote(r.Filepath)
	f := &fakeFile{mode: 0o644}
	h.files[r.Filepath] = f
	return fakeWriter{h, f}, nil
}

// Filecmd implements sftp.FileCmder.
func (h *fakeNode) Filecmd(r *sftp.Request) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	f := h.files[r.Filepath]
	if f == nil && r.Method != "Mkdir" {
		return os.ErrNotExist
	}
	switch r.Method {
	case "Mkdir":
		if f != nil {
			return os.ErrExist
		}
		h.files[r.Filepath] = &fakeFile{mode: os.ModeDir | 0o755}
	case "Setstat":
		if r.AttrFlags().Permissions {
			f.mode = f.mode&os.ModeDir | r.Attributes().FileMode()
		}
	case "Rename", "PosixRename":
		h.files[r.Target] = f
		delete(h.files, r.Filepath)
		h.wrote(r.Target)
		return nil
	case "Remove", "Rmdir":
		delete(h.files, r.Filepath)
	default:
		return errors.New("unsupported")
	}
	h.wrote(r.Filepath)
	return nil
}

// PosixRename implements sftp.PosixRenameFileCmder.
func (h *fakeNode) PosixRename(r *sftp.Request) error { return h.Filecmd(r) }

type fakeInfo struct {
	name string
	*fakeFile
}

func (i fakeInfo) Name() string       { return i.name }
func (i fakeInfo) Size() int64        { return int64(len(i.data)) }
func (i fakeInfo) Mode() os.FileMode  { return i.mode }
func (i fakeInfo) ModTime() time.Time { return time.Unix(0, 0) }
func (i fakeInfo) IsDir() bool        { return i.mode.IsDir() }
func (i fakeInfo) Sys() any           { return nil }

type fakeList []os.FileInfo

func (l fakeList) ListAt(to []os.FileInfo, off int64) (int, error) {
	if off >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(to, l[off:])
	if n < len(to) {
		return n, io.EOF
	}
	return n, nil
}

// Filelist implements sftp.FileLister, for a stat.
func (h *fakeNode) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f := h.files[r.Filepath]
	if f == nil {
		return nil, os.ErrNotExist
	}
	copied := *f
	return fakeList{fakeInfo{path.Base(r.Filepath), &copied}}, nil
}

// fakeCluster is a plan in a directory of its own, and its nodes: s1, c1, c2, ...
type fakeCluster struct {
	t     *testing.T
	dir   string
	plan  string
	nodes map[string]*fakeNode
}

// newFakeCluster writes a plan with one server and some clients. head has the blocks of
// the plan before the inventory, and extra the lines of a node by its name.
func newFakeCluster(t *testing.T, head string, clients int, extra map[string]string) *fakeCluster {
	t.Helper()
	return newFakeServers(t, head, 1, clients, extra)
}

// newFakeServers is newFakeCluster with more servers.
func newFakeServers(t *testing.T, head string, servers, clients int, extra map[string]string) *fakeCluster {
	t.Helper()
	t.Setenv("NORCA_TOKEN", "")
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", "")
	c := &fakeCluster{t: t, dir: t.TempDir(), nodes: map[string]*fakeNode{}}
	c.plan = filepath.Join(c.dir, "plan.yaml")

	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	const program = "fake norca program\n"
	err := tw.WriteHeader(&tar.Header{Name: "norca", Mode: 0o755, Size: int64(len(program))})
	_, werr := tw.Write([]byte(program))
	if err := errors.Join(err, werr, tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	c.write("norca.tar.gz", archive.String())

	text := strings.TrimLeft(head, "\n") + "release: {version: v0.3.0, source: local-path, local_binary_path: norca.tar.gz}\ncni: {install: false}\ninventory:\n"
	for i := range servers + clients {
		name := fmt.Sprintf("s%d", i+1)
		if i >= servers {
			name = fmt.Sprintf("c%d", i-servers+1)
		}
		switch i {
		case 0:
			text += "  masters:\n"
		case servers:
			text += "  clients:\n"
		}
		h := startFakeNode(t, i+1)
		c.nodes[name] = h
		text += fmt.Sprintf("    - host: %s\n      hostname: %s\n      connection: {ssh_user: root, ssh_password: fake-login, ssh_port: %d}\n%s", h.Host, name, h.Port, extra[name])
	}
	c.write("plan.yaml", text)
	return c
}

func (c *fakeCluster) write(name, content string) {
	c.t.Helper()
	p := filepath.Join(c.dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		c.t.Fatal(err)
	}
}

// changePlan replaces a text of the plan.
func (c *fakeCluster) changePlan(from, to string) {
	c.t.Helper()
	data, err := os.ReadFile(c.plan)
	if err != nil {
		c.t.Fatal(err)
	}
	if !strings.Contains(string(data), from) {
		c.t.Fatalf("the plan has no %q", from)
	}
	c.write("plan.yaml", strings.Replace(string(data), from, to, 1))
}

// apply runs the command apply. What it prints goes to a file.
func (c *fakeCluster) apply() {
	c.t.Helper()
	code, stdout, stderr, said := c.applyWith()
	if code != exitOK {
		c.t.Fatalf("apply: exit code %d\n%s%s%s", code, said, stdout, stderr)
	}
	for _, h := range c.nodes {
		h.mu.Lock()
		h.installed = true
		h.mu.Unlock()
	}
}

// applyWith runs the command apply with more arguments. said is what the engine printed.
func (c *fakeCluster) applyWith(args ...string) (code int, stdout, stderr, said string) {
	c.t.Helper()
	log, err := os.Create(filepath.Join(c.t.TempDir(), "apply.log"))
	if err != nil {
		c.t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = log
	code, stdout, stderr = execute(c.t, append([]string{"apply", "-c", c.plan}, args...)...)
	os.Stdout = old
	_ = log.Close()
	text, err := os.ReadFile(log.Name())
	if err != nil {
		c.t.Fatal(err)
	}
	return code, stdout, stderr, string(text)
}

// tree are the files of the directory of the plan, with their contents.
func (c *fakeCluster) tree() map[string]string {
	c.t.Helper()
	res := map[string]string{}
	err := filepath.WalkDir(c.dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		res[p] = ""
		if d.Type().IsRegular() {
			data, err := os.ReadFile(p)
			res[p] = string(data)
			return err
		}
		return nil
	})
	if err != nil {
		c.t.Fatal(err)
	}
	return res
}

// readPlan runs the command plan with more arguments.
func (c *fakeCluster) readPlan(args ...string) (code int, stdout, stderr string) {
	c.t.Helper()
	return c.read("plan", args...)
}

// read runs a command that only reads, with more arguments. It must change nothing,
// neither on a node nor beside the plan, and close its connections.
func (c *fakeCluster) read(command string, args ...string) (code int, stdout, stderr string) {
	c.t.Helper()
	before := c.tree()
	for _, h := range c.nodes {
		h.mu.Lock()
		h.writes = nil
		h.mu.Unlock()
	}
	code, stdout, stderr = execute(c.t, append([]string{command, "-c", c.plan}, args...)...)
	if after := c.tree(); !maps.Equal(before, after) {
		c.t.Errorf("the directory of the plan changed: %q, before it was %q", slices.Sorted(maps.Keys(after)), slices.Sorted(maps.Keys(before)))
	}
	for name, h := range c.nodes {
		h.mu.Lock()
		if len(h.writes) > 0 {
			c.t.Errorf("%s was written: %q", name, h.writes)
		}
		h.mu.Unlock()
		for end := time.Now().Add(5 * time.Second); h.Open() > 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				c.t.Errorf("%s has %d open connections", name, h.Open())
				break
			}
		}
	}
	return code, stdout, stderr
}
