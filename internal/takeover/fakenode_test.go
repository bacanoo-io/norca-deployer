// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/pkg/sftp"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// fakeNode is a machine with an agent: an SSH server of the test process with
// files in memory. It knows the questions of this package and nothing else, so a
// command that is new fails the test.
type fakeNode struct {
	*sshtest.Server

	mu    sync.Mutex
	files map[string]string
	// links lead from a path to another one, and nobody can read the directories of closed.
	links  map[string]string
	closed []string
	// args are the arguments of the agent, nil when none runs. cgroup is where its
	// process is.
	args   []string
	cgroup string
	// agents is how many agents run with the arguments.
	agents int
	// probe is what the machine says about itself.
	probe string
	// api answers a request of the norca program.
	api func(path, token string) (status int, body string)
	// windows answers a command line of a machine with Windows, nil on another one.
	windows func(line string) (string, uint32)
	// cut leaves out the end of the answer about the directories.
	cut bool
	// service is the name of its service there, "" for norca.
	service string
	// dropIns are the lines about the files beside its unit.
	dropIns string
	// disks are those that the storage of a plan can have, and missing the commands that are not
	// there. With noDisks nobody can read them.
	disks   []fakeFS
	missing []string
	noDisks bool
	// mounts is its mountinfo.
	mounts string
	// login are the lines of the variables of its service with the login of the backups.
	login string
	// writes are all files that were written, and commands all that ran.
	writes, commands []string
	// asRoot are the programs that made a command one of root.
	asRoot []string
}

func startNode(t *testing.T, n int) *fakeNode {
	t.Helper()
	h := &fakeNode{agents: 1, files: map[string]string{}, links: map[string]string{}, probe: debianProbe, mounts: "22 1 8:1 / / rw - ext4 /dev/sda1 rw\n", cgroup: "0::/system.slice/norca.service",
		args: []string{"/usr/local/bin/norca", "agent", "-config=/etc/norca.d/norca.hcl"}}
	h.Server = sshtest.Start(t, sshtest.Options{
		Host: fmt.Sprintf("127.0.0.%d", n),
		Exec: func(cmd string, _ []byte) (string, string, uint32) {
			if h.windows != nil {
				out, status := h.windows(cmd)
				return out, "", status
			}
			for _, by := range []string{"sudo", "doas"} {
				if inner, ok := strings.CutPrefix(cmd, by+" -n -- "); ok {
					cmd = inner
					h.mu.Lock()
					h.asRoot = append(h.asRoot, by)
					h.mu.Unlock()
				}
			}
			cmd = strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(cmd, "sh -c '"), "'"), `'\''`, "'")
			out, status, ok := h.run(cmd)
			if !ok {
				t.Errorf("the machine does not know the command %q", cmd)
			}
			return out, "", status
		},
		Files: &sftp.Handlers{FileGet: h, FilePut: h, FileCmd: h, FileList: h},
	})
	return h
}

// dirs answers the question about directories.
func (h *fakeNode) dirs(cmd string) string {
	var b strings.Builder
	for _, m := range regexp.MustCompile(`(?m)^norca_dir (names|place) '(.*)'$`).FindAllStringSubmatch(cmd, -1) {
		a := h.dir(m[2], m[1] == "names")
		b.WriteString("directory\n")
		if a.real != "" {
			b.WriteString("real " + a.real + "\n")
		}
		for _, e := range a.names {
			b.WriteString(map[bool]string{true: "dir ", false: "file "}[e.dir] + e.name + "\n")
		}
		if a.listed {
			b.WriteString("listed\n")
		}
	}
	return b.String() + "norca-end\n"
}

// realOf is a path without links.
func (h *fakeNode) realOf(p string) string {
	for again := true; again; {
		again = false
		for from, to := range h.links {
			if isIn(p, from) {
				p, again = to+p[len(from):], true
			}
		}
	}
	return p
}

// dir is what the machine says of a directory. The files of Windows have the paths of SFTP.
func (h *fakeNode) dir(p string, names bool) *dirAnswer {
	inFiles := func(p string) string {
		if isWindowsPath(p) {
			return "/" + strings.ReplaceAll(p, `\`, "/")
		}
		return p
	}
	real := h.realOf(p)
	if slices.ContainsFunc(h.closed, func(d string) bool { return isIn(real, d) }) {
		return &dirAnswer{}
	}
	if _, file := h.files[real]; file {
		return &dirAnswer{} // a shell cannot go into it
	}
	a := &dirAnswer{real: real, listed: true}
	add := func(p string, dir bool) {
		at := inFiles(real) + "/"
		if in := strings.HasPrefix(p, at) || isWindowsPath(real) && len(p) > len(at) && strings.EqualFold(p[:len(at)], at); in && names {
			name, _, more := strings.Cut(p[len(at):], "/")
			if e := (dirEntry{name, dir || more}); !slices.Contains(a.names, e) {
				a.names = append(a.names, e)
			}
		}
	}
	for f := range h.files {
		add(f, false)
	}
	for f := range h.links {
		add(f, false)
	}
	return a
}

const debianProbe = "ID=debian\nVERSION_ID=\"12\"\n--\nx86_64\n--\nsystemd\n/run/systemd/system\n--\napt-get\nsudo\nbash\nsystemctl\n--\n--\ncgroup2\n--\n0\n"

// run answers a command.
func (h *fakeNode) run(cmd string) (out string, status uint32, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.commands = append(h.commands, cmd)
	switch {
	case cmd == host.ProbeCommand:
		return h.probe, 0, true
	case strings.HasPrefix(cmd, "if [ -e '") && strings.HasSuffix(cmd, "]; then echo present; else echo absent; fi"):
		p, _, _ := strings.Cut(strings.TrimPrefix(cmd, "if [ -e '"), "'")
		if _, ok := h.files[p]; ok {
			return "present\n", 0, true
		}
		return "absent\n", 0, true
	case strings.HasPrefix(cmd, "if [ -e '") && strings.Contains(cmd, "; then cat -- "):
		p, _, _ := strings.Cut(strings.TrimPrefix(cmd, "if [ -e '"), "'")
		return h.files[p], 0, true
	case cmd == linuxAgents:
		var b strings.Builder
		b.WriteString("host machine\n")
		for range h.agents {
			if h.args == nil {
				break
			}
			b.WriteString("process 77\nprogram /usr/local/bin/norca\ndir /\nuser root\nfiles 65536\ncgroup " + h.cgroup + "\n")
			for _, a := range h.args {
				b.WriteString("arg " + a + "\n")
			}
			b.WriteString("env PATH\nenv NORCA_LICENSE\nenv AWS_REGION\n")
			for line := range strings.Lines(h.login) {
				name, _, _ := strings.Cut(line, "=")
				b.WriteString("env " + name + "\n")
			}
		}
		return b.String() + "unit /etc/systemd/system/norca.service\n" + h.dropIns + "norca-end\n", 0, true
	case h.login != "" && cmd == fmt.Sprintf(envLoginLinux, "77"):
		return h.login + "norca-end\n", 0, true
	case strings.HasPrefix(cmd, "norca_path='"):
		p := strings.TrimSuffix(strings.Split(cmd, "\n")[0][len("norca_path='"):], "'")
		if _, ok := h.files[p]; ok {
			return "file\nnorca-end\n", 0, true
		}
		var b strings.Builder
		for f := range h.files {
			if path.Dir(f) == p {
				b.WriteString("in " + path.Base(f) + "\n")
			}
		}
		if b.Len() == 0 {
			return "norca-end\n", 0, true
		}
		return "directory\n" + b.String() + "norca-end\n", 0, true
	case strings.HasPrefix(cmd, "norca_dir() {"):
		out := h.dirs(cmd)
		if h.cut {
			out = strings.TrimSuffix(out, "norca-end\n")
		}
		return out, 0, true
	case cmd == "cat /proc/self/mountinfo":
		return h.mounts, 0, true
	case strings.HasPrefix(cmd, "# storage: ") && h.noDisks:
		return "", 1, true
	case strings.HasPrefix(cmd, "# storage: read the disks\n"):
		out, ok := h.readDisks(cmd)
		return out, 0, ok
	case strings.HasPrefix(cmd, "# storage: where is it mounted\n"):
		return h.places(cmd), 0, true
	case strings.HasPrefix(cmd, "norca_cni='"):
		if strings.Contains(cmd, "'/opt/cni/bin'") {
			return "CNI bridge plugin v1.6.2\nCNI protocol versions supported: 1.0.0\n", 0, true
		}
		return "", 0, true
	case strings.HasPrefix(cmd, "umask 077; mktemp -d "):
		h.files["/tmp/norca-deployer.AbCdEf"] = ""
		return "/tmp/norca-deployer.AbCdEf\n", 0, true
	case strings.HasPrefix(cmd, "rm -rf "):
		dir := strings.Trim(strings.TrimPrefix(cmd, "rm -rf "), "'")
		for f := range h.files {
			if f == dir || strings.HasPrefix(f, dir+"/") {
				delete(h.files, f)
			}
		}
		return "", 0, true
	case strings.Contains(cmd, "'operator' 'api'"):
		token := ""
		for f, text := range h.files {
			if strings.HasPrefix(f, "/tmp/norca-deployer.") && strings.Contains(cmd, ". '"+f+"'") {
				token = strings.Trim(strings.TrimSpace(strings.TrimPrefix(text, "NORCA_TOKEN=")), "'")
			}
		}
		_, after, _ := strings.Cut(cmd, "'-X' 'GET' '")
		p, _, _ := strings.Cut(after, "'")
		status, body := h.api(p, token)
		if status >= 400 {
			return fmt.Sprintf("Unexpected response code: %d Nope\n%s", status, body), 1, true
		}
		return body, 0, true
	}
	return "", 1, false
}

// left are the files that a run left behind, beside those that were there.
func (h *fakeNode) left() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var res []string
	for f := range h.files {
		if strings.HasPrefix(f, "/tmp/") {
			res = append(res, f)
		}
	}
	return res
}

func (h *fakeNode) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	text, ok := h.files[h.realOf(r.Filepath)]
	if !ok {
		return nil, os.ErrNotExist
	}
	return bytes.NewReader([]byte(text)), nil
}

type fakeWriter struct {
	h    *fakeNode
	path string
}

func (w fakeWriter) WriteAt(p []byte, off int64) (int, error) {
	w.h.mu.Lock()
	defer w.h.mu.Unlock()
	w.h.files[w.path] = w.h.files[w.path][:off] + string(p)
	return len(p), nil
}

func (h *fakeNode) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.writes = append(h.writes, r.Filepath)
	h.files[r.Filepath] = ""
	return fakeWriter{h, r.Filepath}, nil
}

func (h *fakeNode) Filecmd(r *sftp.Request) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch r.Method {
	case "Setstat", "Mkdir":
	case "Rename", "PosixRename":
		h.files[r.Target] = h.files[r.Filepath]
		delete(h.files, r.Filepath)
	case "Remove":
		delete(h.files, r.Filepath)
	default:
		return errors.New("unsupported")
	}
	return nil
}

func (h *fakeNode) PosixRename(r *sftp.Request) error { return h.Filecmd(r) }

// Filelist knows the files, and says of each other path outside of the directories of the deployer and the
// system that it is a directory.
func (h *fakeNode) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.files[r.Filepath]; !ok && (r.Filepath == disks.RecordPath || r.Filepath == disks.FstabPath || path.Base(r.Filepath) == "closed-port") {
		return nil, os.ErrNotExist
	}
	return dirList{r.Filepath}, nil
}

// dirList says of a path that it is a directory.
type dirList struct{ path string }

func (d dirList) ListAt(to []os.FileInfo, _ int64) (int, error) { to[0] = d; return 1, io.EOF }
func (d dirList) Name() string                                  { return path.Base(d.path) }
func (d dirList) Size() int64                                   { return 0 }
func (d dirList) Mode() os.FileMode                             { return os.ModeDir | 0o700 }
func (d dirList) ModTime() time.Time                            { return time.Unix(0, 0) }
func (d dirList) IsDir() bool                                   { return true }
func (d dirList) Sys() any                                      { return nil }

// fakeCluster is a region with its machines: the first ones are servers.
type fakeCluster struct {
	nodes    []*fakeNode
	servers  int
	token    string // of the cluster, "" without ACL
	regions  []string
	releases string
	vars     string
	scaling  string // the Variable of node scaling, "" for none
	linkCA   string
	// items are the answers for single Variables by their paths, "" for one whose root key is lost.
	items map[string]string
	// more are entries of the node list without a machine.
	more []map[string]any
	// members are more servers in the list of the members.
	members []map[string]any
	mu      sync.Mutex
	// asked are the requests.
	asked []string
	// opened, closed and most are the connections: how many there were, how many were
	// closed, and how many were there at one time.
	opened, closed, most int
}

// countedConn is a connection that says when it is closed.
type countedConn struct {
	*connector.SSHConnector
	c *fakeCluster
}

func (c countedConn) Close() error {
	c.c.mu.Lock()
	c.c.closed++
	c.c.mu.Unlock()
	return c.SSHConnector.Close()
}

const serverConfig = `region = "eu"
datacenter = "dc1"
data_dir = "/opt/norca"
server {
  enabled = true
  bootstrap_expect = 1
}
`

// windowsText is a configuration for a machine with Windows, whose data is in dataOfWindows.
func windowsText(text string) string {
	return strings.ReplaceAll(text, "/opt/norca", `C:\\Norca\\data`)
}

const dataOfWindows = "/C:/Norca/data"

const clientConfig = `region = "eu"
data_dir = "/opt/norca"
client {
  enabled = true
  cni_path = "/opt/cni/bin"
}
`

func startCluster(t *testing.T, servers, clients int) *fakeCluster {
	t.Helper()
	c := &fakeCluster{servers: servers, regions: []string{"eu"}, releases: "[]", vars: "[]", linkCA: "{}"}
	for i := range servers + clients {
		h := startNode(t, 11+i)
		name := c.name(i)
		h.api = c.answer
		text := clientConfig
		if i < servers {
			text = serverConfig
		}
		h.files["/etc/norca.d/norca.hcl"] = "name = \"" + name + "\"\n" + text
		h.files["/opt/norca/server/node-id"], h.files["/opt/norca/client/client-id"] = c.id(i)+"\n", c.id(i)
		c.nodes = append(c.nodes, h)
	}
	return c
}

func (c *fakeCluster) name(i int) string {
	if i < c.servers {
		return "server-" + strconv.Itoa(i+1)
	}
	return "client-" + strconv.Itoa(i-c.servers+1)
}

// id is the ID of a machine, which its agent keeps in a file.
func (c *fakeCluster) id(i int) string {
	if i < c.servers {
		return "s-" + strconv.Itoa(i+1)
	}
	return fmt.Sprintf("n-%04d", i-c.servers+1)
}

// attributes are those that the list of the nodes has.
func (c *fakeCluster) attributes(i int, os bool) map[string]string {
	res := map[string]string{"norca.version": "1.2.3"}
	if os {
		if res["os.name"] = "debian"; c.nodes[i].windows != nil {
			res["os.name"] = "Microsoft Windows Server 2022 Standard"
		}
	}
	return res
}

func (c *fakeCluster) answer(p, token string) (int, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked = append(c.asked, p)
	u, err := url.Parse(p)
	if err != nil {
		return 400, "bad path"
	}
	if u.Path != "/v1/regions" && token != c.token {
		return 403, "Permission denied"
	}
	text := func(v any) (int, string) {
		data, err := json.Marshal(v)
		if err != nil {
			return 500, err.Error()
		}
		return 200, string(data)
	}
	if v, ok := c.items[u.Path]; ok {
		if v == "" {
			return 500, "no such key \"k-1\" in keyring"
		}
		return 200, v
	}
	switch u.Path {
	case "/v1/regions":
		return text(c.regions)
	case "/v1/agent/members":
		var list []map[string]any
		for i, h := range c.nodes[:c.servers] {
			list = append(list, map[string]any{"Name": c.name(i) + ".eu", "Addr": h.Host, "Status": "alive",
				"Tags": map[string]string{"region": "eu", "dc": "dc1", "norca_vsn": "1.2.3", "id": c.id(i)}})
		}
		return text(map[string]any{"Members": append(list, c.members...)})
	case "/v1/nodes":
		var list []map[string]any
		for i, h := range c.nodes[c.servers:] {
			list = append(list, map[string]any{"ID": c.id(i + c.servers), "Name": c.name(i + c.servers), "Address": h.Host,
				"Status": "ready", "Datacenter": "dc1", "NodePool": "default", "ModifyIndex": 5,
				"Drivers":    map[string]any{"podman": map[string]any{"Detected": true}, "docker": map[string]any{"Detected": false}},
				"Attributes": c.attributes(i+c.servers, u.Query().Get("os") == "true")})
		}
		list = append(list, c.more...)
		q := u.Query()
		if f := q.Get("filter"); f != "" {
			if f != `Meta["norca.node_group"] is not empty` {
				return 400, "a filter that is not known"
			}
			list = slices.DeleteFunc(list, func(n map[string]any) bool { return n["scaled"] == nil })
		}
		slices.SortFunc(list, func(a, b map[string]any) int { return strings.Compare(a["ID"].(string), b["ID"].(string)) })
		list = slices.DeleteFunc(list, func(n map[string]any) bool { return n["ID"].(string) < q.Get("next_token") })
		if n, err := strconv.Atoi(q.Get("per_page")); err == nil && len(list) > n {
			list = list[:n]
		}
		if list == nil {
			return 200, "[]"
		}
		return text(list)
	case "/v1/releases":
		return 200, c.releases
	case "/v1/vars":
		if u.Query().Get("prefix") == "nodescaler/bootstrap/eu" {
			if c.scaling == "" {
				return 200, "[]"
			}
			return 200, `[{"Namespace": "default", "Path": "nodescaler/bootstrap/eu-west"}, {"Namespace": "scaling", "Path": "nodescaler/bootstrap/eu"}]`
		}
		return 200, c.vars
	case "/v1/var/nodescaler/bootstrap/eu":
		if c.scaling != "" && u.Query().Get("namespace") == "scaling" {
			return 200, c.scaling
		}
	case "/v1/mtls/link-ca/status":
		return 200, c.linkCA
	}
	return 404, "no such path"
}

// connect logs in to the machine with an address, whatever its port is.
func (c *fakeCluster) connect(ctx context.Context, node *config.NodeConfig) (connector.Connector, error) {
	i := slices.IndexFunc(c.nodes, func(h *fakeNode) bool { return h.Host == node.Host })
	if i < 0 {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("no route to host")}
	}
	callback, err := connector.HostKeys{Mode: "off"}.Callback()
	if err != nil {
		return nil, err
	}
	conn, err := connector.NewSSHConnector(connector.SSHOptions{Context: ctx, Host: node.Host, Port: c.nodes[i].Port,
		User: node.Connection.SSHUser, Password: "x", HostKeyCallback: callback, Windows: node.Platform == "windows",
		Become: node.Connection.Become, BecomePassword: node.Connection.BecomePassword})
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.opened++
	c.most = max(c.most, c.opened-c.closed)
	return countedConn{conn, c}, nil
}

func writeFile(t *testing.T, p, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// makeWindows makes a machine one with Windows: it knows PowerShell and no sh.
func (h *fakeNode) makeWindows(t *testing.T, name string) {
	t.Helper()
	h.windows = func(line string) (string, uint32) {
		encoded, ok := strings.CutPrefix(line, "powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -EncodedCommand ")
		if len(line) > 8191 {
			t.Errorf("a command line with %d characters", len(line))
		}
		if !ok {
			return "'sh' is not recognized as an internal or external command,\r\n", 1
		}
		raw, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Error(err)
		}
		units := make([]uint16, len(raw)/2)
		for i := range units {
			units[i] = uint16(raw[2*i]) | uint16(raw[2*i+1])<<8
		}
		cmd := string(utf16.Decode(units))
		h.mu.Lock()
		defer h.mu.Unlock()
		h.commands = append(h.commands, cmd)
		const file = `C:\ProgramData\Norca\config\norca.hcl`
		switch {
		case strings.Contains(cmd, "$env:PROCESSOR_ARCHITECTURE"):
			return "AMD64\r\n", 0
		case strings.Contains(cmd, windowsAgents):
			line, err := json.Marshal(`"C:\Norca\norca.exe" agent -config=` + file)
			if err != nil {
				t.Error(err)
			}
			return `{"Host":"` + name + `","Env":[],"Agents":[{"Line":` + string(line) + `,"Program":"C:\\Norca\\norca.exe","Service":"` + cmp.Or(h.service, "norca") + `","User":"LocalSystem"}]}` + "\r\nnorca-end\r\n", 0
		case strings.Contains(cmd, "function norca_dir("):
			return h.dirs(cmd), 0
		case strings.Contains(cmd, listWindows(file)):
			return "file\r\nnorca-end\r\n", 0
		case strings.Contains(cmd, "secure_dir "):
			return "", 0
		case strings.Contains(cmd, "Remove-Item -Recurse -Force"):
			for f := range h.files {
				if strings.Contains(f, "/norca-deployer-") {
					delete(h.files, f)
				}
			}
			return "", 0
		case strings.Contains(cmd, "'operator' 'api'"):
			token := ""
			for f, text := range h.files {
				if strings.HasPrefix(f, "/C:/Windows/Temp/norca-deployer-") && strings.HasSuffix(f, "/token") {
					token = text
				}
			}
			_, after, _ := strings.Cut(cmd, "'-X' 'GET' '")
			p, _, _ := strings.Cut(after, "'")
			status, body := h.api(p, token)
			if status >= 400 {
				return "Unexpected response code: " + strconv.Itoa(status), 1
			}
			return body + "\r\n", 0
		}
		t.Errorf("the machine does not know the command %q", cmd)
		return "", 1
	}
}
