// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// startNode starts a node that answers every command with its name.
func startNode(t *testing.T, name, password string) *sshtest.Server {
	t.Helper()
	return sshtest.Start(t, sshtest.Options{Password: password, Exec: func(string, []byte) (string, string, uint32) { return name + "\n", "", 0 }})
}

// forwardTo is the network behind a test bastion: the nodes by their private
// address.
func forwardTo(nodes map[string]*sshtest.Server) func(string) (string, error) {
	return func(addr string) (string, error) {
		if n := nodes[addr]; n != nil {
			return n.Addr(), nil
		}
		return "", errors.New("no route to host " + addr)
	}
}

// bastionRunner is a runner of a plan in a directory of its own, which has
// its list of known hosts.
func bastionRunner(t *testing.T, vault *crypto.Vault, src string) *Runner {
	t.Helper()
	path := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	r := NewRunner(loadPlanFile(t, path), vault)
	store, err := state.Open(r.plan, vault)
	if err != nil {
		t.Fatal(err)
	}
	r.store = store
	t.Cleanup(r.bastions.close)
	return r
}

// bastionPlan is a plan with one bastion. The nodes are lines of the list of
// the masters.
func bastionPlan(b *sshtest.Server, credentials string, nodes ...string) string {
	return fmt.Sprintf("metadata: {region: eu}\ninventory:\n  bastions:\n    - {name: us-east, host: %s, ssh_port: %d%s}\n  masters:\n    - %s\n",
		b.Host, b.Port, credentials, strings.Join(nodes, "\n    - "))
}

// useNode runs a command on a connected node and writes and reads a file.
func useNode(t *testing.T, conn connector.Connector, name string) {
	t.Helper()
	if out, err := conn.ExecuteCommand("hostname"); err != nil || out != name+"\n" {
		t.Errorf("%s: command: %q, %v", name, out, err)
	}
	if err := conn.CopyFile(strings.NewReader("text of "+name), "/etc/x", 0o600); err != nil {
		t.Errorf("%s: %v", name, err)
	}
	if data, err := conn.ReadFile("/etc/x"); err != nil || string(data) != "text of "+name {
		t.Errorf("%s: file: %q, %v", name, data, err)
	}
}

func TestBastion_BothWays(t *testing.T) {
	const bastionPassword, nodePassword = "bastion-secret", "node-secret"
	_, key, err := crypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatal(err)
	}
	hidden, err := vault.Encrypt(bastionPassword)
	if err != nil {
		t.Fatal(err)
	}

	s1, s2, s3 := startNode(t, "s1", nodePassword), startNode(t, "s2", nodePassword), startNode(t, "s3", nodePassword)
	bastion := sshtest.Start(t, sshtest.Options{Password: bastionPassword,
		Forward: forwardTo(map[string]*sshtest.Server{"10.1.0.11:22": s1, "10.1.0.12:2222": s2})})
	// The third node is behind a port of the bastion, which is on this
	// machine as the node itself is.
	r := bastionRunner(t, vault, bastionPlan(bastion, `, ssh_user: jump, ssh_password: "`+hidden+`"`,
		"{host: 10.1.0.11, hostname: s1, connection: {bastion: us-east, ssh_user: root, ssh_password: "+nodePassword+"}}",
		"{host: 10.1.0.12, hostname: s2, connection: {bastion: us-east, ssh_port: 2222, ssh_user: root, ssh_password: "+nodePassword+"}}",
		fmt.Sprintf("{host: 10.1.0.13, hostname: s3, connection: {bastion: us-east, forward_port: %d, ssh_port: 2200, ssh_user: root, ssh_password: %s}}", s3.Port, nodePassword)))

	for i, name := range []string{"s1", "s2", "s3"} {
		conn, err := r.createConnector(&r.plan.Inventory.Masters[i])
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		useNode(t, conn, name)
		if err := conn.Close(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if logins, through := bastion.Logins.Load(), bastion.Forwarded.Load(); logins != 1 || through != 2 {
		t.Errorf("%d logins to the bastion and %d connections through it, want 1 and 2", logins, through)
	}

	// Each key is under the address of its machine, whatever way it came.
	data, err := os.ReadFile(r.store.KnownHostsPath())
	if err != nil {
		t.Fatal(err)
	}
	for host, s := range map[string]*sshtest.Server{
		fmt.Sprintf("[127.0.0.1]:%d", bastion.Port): bastion, "10.1.0.11": s1, "[10.1.0.12]:2222": s2, "[10.1.0.13]:2200": s3,
	} {
		if line := sshtest.KnownHostsLine(host, s.HostKey()); !strings.Contains(string(data), strings.TrimSpace(line)) {
			t.Errorf("no key of %s in\n%s", host, data)
		}
	}
	if n := strings.Count(string(data), "\n"); n != 4 {
		t.Errorf("%d known hosts, want 4:\n%s", n, data)
	}

	// ssh_port is the port on the node: the firewall of the node keeps it
	// open, not the port of the bastion.
	spec := r.firewallSpec(r.targets(r.plan.Inventory.Masters, true)[2])
	if len(spec.SSHPorts) != 1 || spec.SSHPorts[0] != 2200 {
		t.Errorf("the firewall keeps %v open, want 2200", spec.SSHPorts)
	}
}

// The bastion logs in with a key of the plan, by the paths of the plan, and
// its key is checked as its entry says.
func TestBastion_KeyFileAndStrictHostKey(t *testing.T) {
	login := sshtest.NewPrivateKey(t)
	signer, err := ssh.ParsePrivateKey([]byte(login))
	if err != nil {
		t.Fatal(err)
	}
	node := startNode(t, "s1", "x")
	bastion := sshtest.Start(t, sshtest.Options{Key: signer.PublicKey(), Forward: forwardTo(map[string]*sshtest.Server{"10.1.0.11:22": node})})
	src := bastionPlan(bastion, ", ssh_user: jump, ssh_key_path: jump, host_key_checking: strict, known_hosts_file: known",
		"{host: 10.1.0.11, connection: {bastion: us-east, ssh_user: root, ssh_password: x}}")

	for _, tt := range []struct {
		name string
		key  ssh.PublicKey
		want string
	}{{"its key", bastion.HostKey(), ""}, {"another key", node.HostKey(), "changed"}} {
		t.Run(tt.name, func(t *testing.T) {
			r := bastionRunner(t, nil, src)
			t.Chdir(t.TempDir()) // the paths are not those of the working directory
			for name, text := range map[string]string{"jump": login, "known": sshtest.KnownHostsLine(fmt.Sprintf("[127.0.0.1]:%d", bastion.Port), tt.key)} {
				if err := os.WriteFile(filepath.Join(r.plan.BaseDir(), name), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			logins := bastion.Logins.Load()
			conn, err := r.createConnector(&r.plan.Inventory.Masters[0])
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "bastion us-east (") {
					t.Fatalf("got %v, want %q", err, tt.want)
				}
				if bastion.Logins.Load() != logins {
					t.Error("the credentials went to a machine with another key")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			useNode(t, conn, "s1")
			_ = conn.Close()
		})
	}
}

// A mistyped port leads to another node: it is refused on the first contact,
// before the credentials go there.
func TestBastion_ForwardPortOfAnotherNode(t *testing.T) {
	node := startNode(t, "s1", "x")
	bastion := sshtest.Start(t, sshtest.Options{Password: "b", Forward: forwardTo(map[string]*sshtest.Server{"10.1.0.11:22": node})})
	r := bastionRunner(t, nil, bastionPlan(bastion, ", ssh_user: jump, ssh_password: b",
		"{host: 10.1.0.11, connection: {bastion: us-east, ssh_user: root, ssh_password: x}}",
		fmt.Sprintf("{host: 10.1.0.12, connection: {bastion: us-east, forward_port: %d, ssh_user: root, ssh_password: other-secret}}", node.Port)))
	conn, err := r.createConnector(&r.plan.Inventory.Masters[0])
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	logins := node.Logins.Load()
	_, err = r.createConnector(&r.plan.Inventory.Masters[1])
	if err == nil || !strings.HasPrefix(err.Error(), "10.1.0.12:22 through the bastion us-east") || !strings.Contains(err.Error(), "known for 10.1.0.11") {
		t.Errorf("got %v", err)
	}
	if node.Logins.Load() != logins {
		t.Error("the credentials of the node went to another machine")
	}
}

// Ten nodes behind a bastion that refuses the login: it is tried once, and
// one message says it, with the nodes. Too many tries lock the user out.
func TestBastion_LoginFailsOnce(t *testing.T) {
	bastion := sshtest.Start(t, sshtest.Options{Password: "right"})
	var nodes []string
	for i := range 10 {
		nodes = append(nodes, fmt.Sprintf("{host: 10.1.0.%d, connection: {bastion: us-east, ssh_user: root, ssh_password: node-secret}}", 11+i))
	}
	r := bastionRunner(t, nil, bastionPlan(bastion, ", ssh_user: jump, ssh_password: wrong-secret", nodes...))
	err := r.Apply(t.Context())
	if err == nil {
		t.Fatal("no error")
	}
	text := err.Error()
	if n := bastion.Logins.Load(); n != 1 {
		t.Errorf("%d logins, want 1", n)
	}
	if n := strings.Count(text, "bastion us-east (127.0.0.1:"); n != 1 {
		t.Errorf("the bastion is named %d times, want once:\n%s", n, text)
	}
	for _, want := range []string{"nothing was changed", "unable to authenticate", "10.1.0.11", "10.1.0.20"} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	if strings.Contains(text, "secret") {
		t.Errorf("a password is in the error:\n%s", text)
	}
}

// A bastion that cannot be used stops only its own nodes.
func TestBastion_OtherNodesGoOn(t *testing.T) {
	node := startNode(t, "s2", "x")
	bastion := sshtest.Start(t, sshtest.Options{Password: "right"})
	r := bastionRunner(t, nil, bastionPlan(bastion, ", ssh_user: jump, ssh_password: wrong",
		"{host: 10.1.0.11, connection: {bastion: us-east, ssh_user: root, ssh_password: x}}",
		fmt.Sprintf("{host: 127.0.0.1, connection: {ssh_port: %d, ssh_user: root, ssh_password: x}}", node.Port)))
	if _, err := r.createConnector(&r.plan.Inventory.Masters[0]); err == nil {
		t.Error("the node behind the bastion was reached")
	}
	conn, err := r.createConnector(&r.plan.Inventory.Masters[1])
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
}

// A secret of the bastion that cannot be decrypted is an error, and is never
// used as it is written.
func TestBastion_SecretWithoutAMasterKey(t *testing.T) {
	bastion := sshtest.Start(t, sshtest.Options{})
	for _, key := range []string{"ssh_password", "ssh_private_key", "ssh_key_passphrase"} {
		more := ""
		if key == "ssh_key_passphrase" {
			more = ", ssh_password: x"
		}
		r := bastionRunner(t, nil, bastionPlan(bastion, ", ssh_user: jump, "+key+`: "!enc:v1:aes-gcm:b3du"`+more,
			"{host: 10.1.0.11, connection: {bastion: us-east, ssh_user: root, ssh_password: x}}"))
		_, err := r.createConnector(&r.plan.Inventory.Masters[0])
		if err == nil || !strings.Contains(err.Error(), "no master key") || !strings.Contains(err.Error(), "bastion us-east") || strings.Contains(err.Error(), "b3du") {
			t.Errorf("%s: %v", key, err)
		}
	}
	if n := bastion.Accepted.Load(); n != 0 {
		t.Errorf("%d connections to the bastion", n)
	}
}

// The session breaks while a node works: the command fails and names the
// bastion, and the next connection has a new session.
func TestBastion_BrokenSession(t *testing.T) {
	started, wait := make(chan struct{}), make(chan struct{})
	first := sync.OnceFunc(func() { close(started); <-wait })
	node := sshtest.Start(t, sshtest.Options{Password: "x", Exec: func(cmd string, _ []byte) (string, string, uint32) {
		if strings.Contains(cmd, "sleep 60") {
			first()
		}
		return "s1\n", "", 0
	}})
	t.Cleanup(func() { close(wait) })
	bastion := sshtest.Start(t, sshtest.Options{Password: "b", Forward: forwardTo(map[string]*sshtest.Server{"10.1.0.11:22": node})})
	r := bastionRunner(t, nil, bastionPlan(bastion, ", ssh_user: jump, ssh_password: b",
		"{host: 10.1.0.11, connection: {bastion: us-east, ssh_user: root, ssh_password: x}}"))
	conn, err := r.createConnector(&r.plan.Inventory.Masters[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() { <-started; bastion.Break() }()
	if _, err := conn.ExecuteCommand("sleep 60"); err == nil || !strings.HasPrefix(err.Error(), "10.1.0.11:22 through the bastion us-east: ") {
		t.Errorf("the running command: %v", err)
	}
	if _, err := conn.ExecuteCommand("hostname"); err == nil || !strings.Contains(err.Error(), "the bastion us-east") {
		t.Errorf("a command after it: %v", err)
	}
	again, err := r.createConnector(&r.plan.Inventory.Masters[0])
	if err != nil {
		t.Fatal(err)
	}
	useNode(t, again, "s1")
	_ = again.Close()
	if n := bastion.Sessions.Load(); n != 2 {
		t.Errorf("%d sessions, want 2", n)
	}
}

// An abort ends a login that waits for a silent bastion.
func TestBastion_AbortDuringTheLogin(t *testing.T) {
	bastion := sshtest.Start(t, sshtest.Options{Silent: true})
	r := bastionRunner(t, nil, bastionPlan(bastion, ", ssh_user: jump, ssh_password: b",
		"{host: 10.1.0.11, connection: {bastion: us-east, ssh_user: root, ssh_password: x}}",
		"{host: 10.1.0.12, connection: {bastion: us-east, ssh_user: root, ssh_password: x}}"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.Abort = ctx
	go func() {
		for bastion.Accepted.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	start := time.Now()
	if err := r.Apply(ctx); !errors.Is(err, context.Canceled) || time.Since(start) > 10*time.Second {
		t.Errorf("after %s: %v", time.Since(start), err)
	}
}

// The session ends with the run, also with one that fails, and there is none
// when no node needs it.
func TestBastion_ClosedWithTheRun(t *testing.T) {
	node := startNode(t, "no facts", "x")
	bastion := sshtest.Start(t, sshtest.Options{Password: "b", Forward: forwardTo(map[string]*sshtest.Server{"10.1.0.11:22": node})})
	r := bastionRunner(t, nil, bastionPlan(bastion, ", ssh_user: jump, ssh_password: b",
		"{host: 10.1.0.11, connection: {bastion: us-east, ssh_user: root, ssh_password: x}}"))
	if err := r.Apply(t.Context()); err == nil {
		t.Fatal("the node has no facts, and the apply went on")
	}
	if n := bastion.Sessions.Load(); n != 1 {
		t.Errorf("%d sessions, want 1", n)
	}
	for deadline := time.Now().Add(5 * time.Second); bastion.Open() > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the session of the bastion is still open after the apply")
		}
	}

	r = bastionRunner(t, nil, bastionPlan(bastion, "",
		fmt.Sprintf("{host: 10.1.0.12, connection: {bastion: us-east, forward_port: %d, ssh_user: root, ssh_password: x}}", node.Port)))
	if err := r.Apply(t.Context()); err == nil {
		t.Fatal("the node has no facts, and the apply went on")
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	r = bastionRunner(t, nil, bastionPlan(bastion, ", ssh_user: jump, ssh_password: b",
		"{host: 10.1.0.11, connection: {bastion: us-east, ssh_user: root, ssh_password: x}}"))
	if err := r.Apply(ended); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	if n := bastion.Accepted.Load(); n != 1 {
		t.Errorf("%d connections to the bastion, want the one of the first run", n)
	}
}

// The bastion of a node that leaves is opened before the first change too.
func TestBastion_OfADecommissionedNode(t *testing.T) {
	bastion := sshtest.Start(t, sshtest.Options{Password: "b"})
	master := startNode(t, "s1", "x")
	src := bastionPlan(bastion, ", ssh_user: jump, ssh_password: b",
		fmt.Sprintf("{host: 127.0.0.1, hostname: s1, connection: {ssh_port: %d, ssh_user: root, ssh_password: x}}", master.Port)) +
		"  decommission:\n    - {hostname: w1, host: 10.1.0.21, role: client, connection: {bastion: us-east, ssh_user: root, ssh_password: x}}\n"
	if err := bastionRunner(t, nil, src).Apply(t.Context()); err == nil {
		t.Fatal("the master has no facts, and the apply went on")
	}
	if n := bastion.Sessions.Load(); n != 1 {
		t.Errorf("%d sessions, want 1", n)
	}
	src = strings.Replace(src, "role: client", "role: client, unreachable: true", 1)
	if err := bastionRunner(t, nil, src).Apply(t.Context()); err == nil {
		t.Fatal("the master has no facts, and the apply went on")
	}
	if n := bastion.Sessions.Load(); n != 1 {
		t.Errorf("%d sessions, want none for a machine that is gone", n-1)
	}
}

func TestDecommission_Bastion(t *testing.T) {
	inPlan := func(entry string) string {
		return `metadata: {region: eu}
inventory:
  bastions:
    - {name: us-east, host: 192.0.2.1, ssh_user: jump, ssh_password: b}
    - {name: new, host: 192.0.2.2, ssh_user: jump, ssh_password: b}
    - {name: door, host: 192.0.2.3}
  masters: [{host: 10.9.0.1, hostname: s1, connection: {bastion: door, forward_port: 2200}}]
  decommission: [{hostname: w2` + entry + "}]\n"
	}
	name := func(s string) *string { return &s }
	tests := []struct {
		name, entry, bastion string // the bastion of the installed node, "" for none
		port                 int
		want                 string // bastion:port and user, or the error
	}{
		{"nothing stored", "", "", 0, "direct root"},
		{"the stored bastion", "", "us-east", 0, "us-east:0 root"},
		{"the stored bastion and port", "", "us-east", 2202, "us-east:2202 root"},
		{"another user, the stored bastion", ", connection: {ssh_user: ops}", "us-east", 2202, "us-east:2202 ops"},
		{"only a bastion", ", connection: {bastion: new}", "us-east", 0, "new:0 root"},
		{"only a bastion, for one with a port", ", connection: {bastion: new}", "us-east", 2202, "new:0 root"},
		{"only the same bastion", ", connection: {bastion: us-east}", "us-east", 2202, "us-east:2202 root"},
		{"only a bastion, nothing stored", ", connection: {bastion: new}", "", 0, "new:0 root"},
		{"only a port", ", connection: {forward_port: 2203}", "us-east", 2202, "us-east:2203 root"},
		{"a bastion and a user", ", connection: {bastion: new, ssh_user: ops}", "us-east", 2202, "new:0 ops"},
		{"direct on purpose", `, connection: {bastion: ""}`, "us-east", 2202, "direct root"},
		{"direct on purpose with a user", `, connection: {bastion: "", ssh_user: ops}`, "us-east", 2202, "direct ops"},
		{"local now", ", connection: {mode: local}", "us-east", 2202, "direct "},
		{"a bastion that is gone", "", "old", 0, `error: decommission w2: connection.bastion "old"`},
		{"a bastion that is gone, another one", ", connection: {bastion: new}", "old", 2202, "new:0 root"},
		{"a bastion that is gone with the machine", ", unreachable: true", "old", 0, "old:0 root"},
		{"only a port, nothing stored", ", connection: {forward_port: 2203}", "", 0, "error: decommission w2: connection.forward_port"},
		{"a stored bastion without a login", "", "door", 0, "error: decommission w2: "},
		{"the port of a node of the plan", "", "door", 2200, "error: decommission w2: "},
		{"a machine that is gone, the port of a node of the plan", ", unreachable: true", "door", 2200, "door:2200 root"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
			c := &inst.Nodes["w2"].Node.Connection
			c.SSHKeyPath, c.ForwardPort = "keys/w2", tt.port
			if tt.bastion != "" {
				c.Bastion = name(tt.bastion)
			}
			decom, _, err := resolveDecommission(loadPlan(t, inPlan(tt.entry)), inst)
			if want, ok := strings.CutPrefix(tt.want, "error: "); ok {
				if err == nil || !strings.HasPrefix(err.Error(), want) {
					t.Errorf("got %v, want %q", err, want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := decom[0].Connection
			way := "direct"
			if got.Bastion != nil && *got.Bastion != "" {
				way = fmt.Sprintf("%s:%d", *got.Bastion, got.ForwardPort)
			} else if got.ForwardPort != 0 {
				way = "a port without a bastion"
			}
			if way += " " + got.SSHUser; way != tt.want {
				t.Errorf("got %q, want %q", way, tt.want)
			}
			// The credentials of the node stay when the entry has none.
			if !strings.Contains(tt.entry, "ssh_user") && !strings.Contains(tt.entry, "local") && got.SSHKeyPath != "keys/w2" {
				t.Errorf("the stored key is lost: %+v", got)
			}
			if c.ForwardPort != tt.port {
				t.Error("the list of installed nodes was changed")
			}
		})
	}

	// The error comes before the first change, and `plan` has it too.
	inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
	inst.Nodes["w2"].Node.Connection.Bastion = name("old")
	r := bastionRunner(t, nil, inPlan(""))
	saved, err := r.store.LoadInstalled("eu")
	if err != nil {
		t.Fatal(err)
	}
	saved.Nodes = inst.Nodes
	if err := r.store.SaveInstalled(saved); err != nil {
		t.Fatal(err)
	}
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		t.Errorf("a connection to %s", n.Host)
		return nil, net.ErrClosed
	}
	if err := r.Apply(t.Context()); err == nil || !strings.Contains(err.Error(), `connection.bastion "old"`) {
		t.Errorf("apply: %v", err)
	}
	if _, err := InventoryReport(r.plan, nil); err == nil || !strings.Contains(err.Error(), `connection.bastion "old"`) {
		t.Errorf("plan: %v", err)
	}
}

// The list of installed nodes keeps the name of the bastion and the port,
// and nothing else of the bastion.
func TestBastion_InTheInstalledNodes(t *testing.T) {
	r := bastionRunner(t, nil, `metadata: {region: eu}
inventory:
  bastions: [{name: us-east, host: bastion.example.com, ssh_user: jump, ssh_password: bastion-secret}]
  masters: [{host: 10.9.0.1, hostname: s1, connection: {bastion: us-east, forward_port: 2201}}]
  clients: [{host: 10.9.0.2, hostname: w1, connection: {bastion: ""}}]
`)
	inst, err := r.store.LoadInstalled("eu")
	if err != nil {
		t.Fatal(err)
	}
	inst.Record(&r.plan.Inventory.Masters[0], config.RoleMaster, "v0.2.0", nil)
	inst.Record(&r.plan.Inventory.Clients[0], config.RoleClient, "v0.2.0", nil)
	if err := r.store.SaveInstalled(inst); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(r.store.Path("nodes-eu.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "secret") || strings.Contains(string(data), "bastion.example.com") {
		t.Errorf("the list has the bastion:\n%s", data)
	}
	again, err := r.store.LoadInstalled("eu")
	if err != nil {
		t.Fatal(err)
	}
	if c := again.Nodes["s1"].Node.Connection; c.Bastion == nil || *c.Bastion != "us-east" || c.ForwardPort != 2201 {
		t.Errorf("s1: %+v", c)
	}
	if c := again.Nodes["w1"].Node.Connection; c.Bastion == nil || *c.Bastion != "" {
		t.Errorf("the written \"\" of w1 is lost: %+v", c)
	}
}
