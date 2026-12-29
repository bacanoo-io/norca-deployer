// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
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
	"golang.org/x/crypto/ssh"
)

// fakeNode is a Linux node for the tests of the commands: an SSH server of the test
// process, with files in memory. It answers the questions of the deployer as a node
// that is new, or as one that an apply set up.
type fakeNode struct {
	host string
	port int

	mu    sync.Mutex
	files map[string]*fakeFile
	// installed: an apply was here. running: its agent runs.
	installed, running bool
	// writes are the paths that were written, but for the private files of a call of
	// the norca program.
	writes []string
	cmds   []string
	// answer, when set, answers a command first. It runs without the lock.
	answer func(cmd string) (out string, status uint32, ok bool)
	conns  map[net.Conn]bool

	listener net.Listener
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
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(signer)
	h := &fakeNode{host: fmt.Sprintf("127.0.0.%d", n), files: map[string]*fakeFile{}, conns: map[net.Conn]bool{}}
	ln, err := net.Listen("tcp", h.host+":0")
	if err != nil {
		t.Skipf("this machine has no address %s: %v", h.host, err)
	}
	h.listener, h.port = ln, ln.Addr().(*net.TCPAddr).Port
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go h.serve(c, cfg)
		}
	}()
	return h
}

func (h *fakeNode) serve(c net.Conn, cfg *ssh.ServerConfig) {
	h.mu.Lock()
	h.conns[c] = true
	h.mu.Unlock()
	defer func() {
		_ = c.Close()
		h.mu.Lock()
		delete(h.conns, c)
		h.mu.Unlock()
	}()
	_, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		ch, chReqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go h.session(ch, chReqs)
	}
}

func (h *fakeNode) session(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	for req := range reqs {
		switch req.Type {
		case "exec":
			var p struct{ Command string }
			_ = ssh.Unmarshal(req.Payload, &p)
			_ = req.Reply(true, nil)
			out, status := h.run(p.Command)
			_, _ = io.WriteString(ch, out)
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
			return
		case "subsystem":
			_ = req.Reply(true, nil)
			srv := sftp.NewRequestServer(ch, sftp.Handlers{FileGet: h, FilePut: h, FileCmd: h, FileList: h})
			_ = srv.Serve()
			_ = srv.Close()
			return
		default:
			_ = req.Reply(false, nil)
		}
	}
}

// connections counts the open connections.
func (h *fakeNode) connections() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.conns)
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
	h.cmds = append(h.cmds, cmd)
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
	case strings.Contains(cmd, "/v1/agent/health"):
		return httpOK + `{"server":{"ok":true},"client":{"ok":true}}`, 0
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

// stop makes the node one that nobody reaches.
func (h *fakeNode) stop() { _ = h.listener.Close() }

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
	for i := range clients + 1 {
		name := fmt.Sprintf("c%d", i)
		switch i {
		case 0:
			name = "s1"
			text += "  masters:\n"
		case 1:
			text += "  clients:\n"
		}
		h := startFakeNode(t, i+1)
		c.nodes[name] = h
		text += fmt.Sprintf("    - host: %s\n      hostname: %s\n      connection: {ssh_user: root, ssh_password: fake-login, ssh_port: %d}\n%s", h.host, name, h.port, extra[name])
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
	log, err := os.Create(filepath.Join(c.t.TempDir(), "apply.log"))
	if err != nil {
		c.t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = log
	code, out, stderr := execute(c.t, "apply", "-c", c.plan)
	os.Stdout = stdout
	_ = log.Close()
	if code != exitOK {
		said, _ := os.ReadFile(log.Name())
		c.t.Fatalf("apply: exit code %d\n%s%s%s", code, said, out, stderr)
	}
	for _, h := range c.nodes {
		h.mu.Lock()
		h.installed = true
		h.mu.Unlock()
	}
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

// readPlan runs the command plan with more arguments. It must change nothing, neither on
// a node nor beside the plan, and close its connections.
func (c *fakeCluster) readPlan(args ...string) (code int, stdout, stderr string) {
	c.t.Helper()
	before := c.tree()
	for _, h := range c.nodes {
		h.mu.Lock()
		h.writes = nil
		h.mu.Unlock()
	}
	code, stdout, stderr = execute(c.t, append([]string{"plan", "-c", c.plan}, args...)...)
	if after := c.tree(); !maps.Equal(before, after) {
		c.t.Errorf("the directory of the plan changed: %q, before it was %q", slices.Sorted(maps.Keys(after)), slices.Sorted(maps.Keys(before)))
	}
	for name, h := range c.nodes {
		h.mu.Lock()
		if len(h.writes) > 0 {
			c.t.Errorf("%s was written: %q", name, h.writes)
		}
		h.mu.Unlock()
		for end := time.Now().Add(5 * time.Second); h.connections() > 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				c.t.Errorf("%s has %d open connections", name, h.connections())
				break
			}
		}
	}
	return code, stdout, stderr
}
