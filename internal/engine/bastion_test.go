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

// All nodes are connected at the same time. Whichever is first, the node with
// the wrong port is the one that is refused, and the other one is not.
func TestBastion_ForwardPortOfAnotherNodeInEveryOrder(t *testing.T) {
	node := startNode(t, "s1", "x")
	bastion := sshtest.Start(t, sshtest.Options{Password: "b", Forward: func(string) (string, error) {
		time.Sleep(20 * time.Millisecond) // the tunnel is slower than the port
		return node.Addr(), nil
	}})
	nodes := []string{
		"{host: 10.1.0.11, connection: {bastion: us-east, ssh_user: root, ssh_password: x}}",
		fmt.Sprintf("{host: 10.1.0.12, connection: {bastion: us-east, forward_port: %d, ssh_user: root, ssh_password: x}}", node.Port),
	}
	for i := range 10 {
		if i == 5 {
			nodes[0], nodes[1] = nodes[1], nodes[0]
		}
		r := bastionRunner(t, nil, bastionPlan(bastion, ", ssh_user: jump, ssh_password: b", nodes...))
		ts := r.targets(r.plan.Inventory.Masters, true)
		r.probeAll(t.Context(), ts)
		closeAll(ts)
		for _, target := range ts {
			refused := target.err != nil && strings.Contains(target.err.Error(), "host key")
			if wrong := target.node.Host == "10.1.0.12"; refused != wrong {
				t.Fatalf("round %d, %s: %v", i, target.node.Host, target.err)
			}
			if refused && !strings.Contains(target.err.Error(), "known for 10.1.0.11") {
				t.Fatalf("round %d: %v", i, target.err)
			}
		}
	}
}

// A bastion that only a client or a leaving node needs does not stop the
// servers. Its login is tried first, so the fault is said before they are
// changed. For a server the error comes at once, and says it alone.
func TestBastion_WarningOfAFailedLogin(t *testing.T) {
	master := startNode(t, "s1", "x")
	bastion := sshtest.Start(t, sshtest.Options{Password: "right"})
	const behind = "connection: {bastion: us-east, ssh_user: root, ssh_password: x}}"
	direct := fmt.Sprintf("{host: 127.0.0.1, hostname: s1, connection: {ssh_port: %d, ssh_user: root, ssh_password: x}}", master.Port)
	for _, tt := range []struct {
		name, master, rest string
		warnings           int
	}{
		{"clients", direct, "  clients:\n    - {host: 10.1.0.21, " + behind + "\n    - {host: 10.1.0.22, " + behind + "\n", 1},
		{"a leaving node", direct, "  decommission:\n    - {hostname: w1, host: 10.1.0.21, role: client, " + behind + "\n", 1},
		{"a server", "{host: 10.1.0.11, " + behind, "", 0},
		{"a server and a client", "{host: 10.1.0.11, " + behind, "  clients:\n    - {host: 10.1.0.21, " + behind + "\n", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := bastionRunner(t, nil, bastionPlan(bastion, ", ssh_user: jump, ssh_password: wrong-secret", tt.master)+tt.rest)
			if err := r.loadInventory(); err != nil {
				t.Fatal(err)
			}
			out := captureStdout(t, func() { r.openBastions(t.Context()) })
			if n := strings.Count(out, "[WARN]"); n != tt.warnings {
				t.Errorf("%d warnings, want %d:\n%s", n, tt.warnings, out)
			}
			if tt.warnings > 0 && (!strings.Contains(out, "[WARN] bastion us-east (") || !strings.Contains(out, "unable to authenticate")) {
				t.Errorf("the warning says too little:\n%s", out)
			}
			if strings.Contains(out, "wrong-secret") {
				t.Errorf("the password is in the output:\n%s", out)
			}
		})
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

// The password of the bastion changed during the run, and its session breaks:
// one more login says so, not one for each node.
func TestBastion_LoginRefusedAfterABreak(t *testing.T) {
	node := startNode(t, "s1", "x")
	bastion := sshtest.Start(t, sshtest.Options{Password: "b", Forward: func(string) (string, error) { return node.Addr(), nil }})
	r := bastionRunner(t, nil, bastionPlan(bastion, ", ssh_user: jump, ssh_password: b",
		"{host: 10.1.0.11, connection: {bastion: us-east, ssh_user: root, ssh_password: x}}"))
	r.openBastions(t.Context())
	bastion.SetPassword("another")
	bastion.Break()
	for range 5 {
		if _, err := r.createConnector(&r.plan.Inventory.Masters[0]); err == nil || !strings.Contains(err.Error(), "bastion us-east (") {
			t.Errorf("got %v", err)
		}
	}
	if n := bastion.Logins.Load(); n != 2 {
		t.Errorf("%d logins, want 2", n)
	}
}

// An abort while the bastion is gone without a word: the run ends after some
// seconds.
func TestBastion_AbortWithADeadBastion(t *testing.T) {
	started, wait := make(chan struct{}), make(chan struct{})
	first := sync.OnceFunc(func() { close(started) })
	node := sshtest.Start(t, sshtest.Options{Password: "x", Exec: func(string, []byte) (string, string, uint32) {
		first()
		<-wait
		return "", "", 0
	}})
	t.Cleanup(func() { close(wait) })
	bastion := sshtest.Start(t, sshtest.Options{Password: "b", Forward: func(string) (string, error) { return node.Addr(), nil }})
	r := bastionRunner(t, nil, bastionPlan(bastion, ", ssh_user: jump, ssh_password: b",
		"{host: 10.1.0.11, connection: {bastion: us-east, ssh_user: root, ssh_password: x}}",
		"{host: 10.1.0.12, connection: {bastion: us-east, ssh_user: root, ssh_password: x, host_key_checking: off}}"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.Abort = ctx
	go func() { <-started; t.Cleanup(bastion.Freeze()); cancel() }()
	start := time.Now()
	if err := r.Apply(ctx); !errors.Is(err, context.Canceled) || time.Since(start) > 15*time.Second {
		t.Errorf("after %s: %v", time.Since(start), err)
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
    - {name: nat, host: 10.9.0.7}
  masters: [{host: 10.9.0.1, hostname: s1, connection: {bastion: door, forward_port: 2200}}]
  clients: [{host: 10.9.0.7, hostname: s2}]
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
		{"the stored port is the SSH port of a node of the plan", "", "nat", 22, "error: decommission w2: 10.9.0.7:22 is the SSH address of s2 in the plan"},
		{"the stored port is that of the bastion itself", "", "us-east", 22, "error: decommission w2: 192.0.2.1:22 is the SSH port of the bastion us-east"},
		{"the SSH port of a direct node is a port of a node of the plan", `, connection: {bastion: "", ssh_port: 2200}`, "us-east", 0,
			"error: decommission w2: its SSH address 192.0.2.3:2200 "},
		{"a machine that is gone, the port of a node of the plan", ", unreachable: true", "door", 2200, "door:2200 root"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
			c := &inst.Nodes["w2"].Node.Connection
			c.SSHKeyPath, c.ForwardPort = "keys/w2", tt.port
			if strings.Contains(tt.want, "192.0.2.3:2200") {
				inst.Nodes["w2"].Node.Host = "192.0.2.3"
			}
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

// What the entry writes about the connection counts, key by key. The rest is
// that of the installed node, also when the entry has no login of its own.
func TestDecommission_WrittenConnectionKeys(t *testing.T) {
	name := "us-east"
	stored := config.ConnectionConfig{Mode: "ssh", SSHUser: "deploy", SSHKeyPath: "keys/w2", SSHKeyPassphrase: "phrase", SSHPort: 2222,
		Become: true, BecomeMethod: "sudo", BecomePassword: "root-secret", HostKeyChecking: config.HostKeyStrict, KnownHostsFile: "kh", Bastion: &name}
	other := "new"
	agentLogin := func(c *config.ConnectionConfig) {
		c.SSHKeyPath, c.SSHKeyPassphrase, c.SSHAgent, c.SSHCertificatePath = "w2.pub", "", true, "w2-cert.pub"
	}
	tests := []struct {
		name, entry string
		stored      func(c *config.ConnectionConfig) // how the stored one differs
		want        func(c *config.ConnectionConfig) // what differs from the stored one
	}{
		{"nothing", "{}", nil, func(*config.ConnectionConfig) {}},
		{"only the bastion keeps strict", "{bastion: new}", nil, func(c *config.ConnectionConfig) { c.Bastion = &other }},
		{"strict and its file over off", "{bastion: new, forward_port: 2203, host_key_checking: strict, known_hosts_file: mine}",
			func(c *config.ConnectionConfig) { c.HostKeyChecking, c.KnownHostsFile = config.HostKeyOff, "" },
			func(c *config.ConnectionConfig) {
				c.Bastion, c.ForwardPort, c.HostKeyChecking, c.KnownHostsFile = &other, 2203, config.HostKeyStrict, "mine"
			}},
		{"only strict over tofu", "{host_key_checking: strict}", func(c *config.ConnectionConfig) { c.HostKeyChecking = config.HostKeyTOFU },
			func(c *config.ConnectionConfig) { c.HostKeyChecking = config.HostKeyStrict }},
		{"only the file keeps strict", "{known_hosts_file: mine}", nil, func(c *config.ConnectionConfig) { c.KnownHostsFile = "mine" }},
		{"the file with a user keeps strict", "{known_hosts_file: mine, ssh_user: deploy}", nil, func(c *config.ConnectionConfig) { c.KnownHostsFile = "mine" }},
		{"only the port", "{ssh_port: 2200}", nil, func(c *config.ConnectionConfig) { c.SSHPort = 2200 }},
		{"only become", "{become: true, become_method: doas}", func(c *config.ConnectionConfig) { c.Become, c.BecomePassword = false, "" },
			func(c *config.ConnectionConfig) { c.Become, c.BecomeMethod, c.BecomePassword = true, "doas", "" }},
		{"only the password of become", "{become_password: new-secret}", nil, func(c *config.ConnectionConfig) { c.BecomePassword = "new-secret" }},
		{"only the passphrase", "{ssh_key_passphrase: p2}", nil, func(c *config.ConnectionConfig) { c.SSHKeyPassphrase = "p2" }},
		{"another key, the stored user", "{ssh_key_path: keys/new}", nil, func(c *config.ConnectionConfig) { c.SSHKeyPath, c.SSHKeyPassphrase = "keys/new", "" }},
		{"a key file over a stored key", "{ssh_key_path: keys/new}", func(c *config.ConnectionConfig) { c.SSHKeyPath, c.SSHPrivateKey = "", "PEM" },
			func(c *config.ConnectionConfig) {
				c.SSHKeyPath, c.SSHKeyPassphrase, c.SSHPrivateKey = "keys/new", "", ""
			}},
		{"nothing, the stored agent and certificate", "{}", agentLogin, func(*config.ConnectionConfig) {}},
		{"another user, the stored agent and certificate", "{ssh_user: ops, become: true}", agentLogin, func(c *config.ConnectionConfig) {
			c.SSHUser, c.BecomeMethod, c.BecomePassword = "ops", "", ""
		}},
		{"a key over the stored agent and certificate", "{ssh_key_path: keys/new}", agentLogin, func(c *config.ConnectionConfig) {
			c.SSHKeyPath, c.SSHAgent, c.SSHCertificatePath = "keys/new", false, ""
		}},
		{"a password over the stored agent and certificate", "{ssh_password: p}", agentLogin, func(c *config.ConnectionConfig) {
			c.SSHKeyPath, c.SSHAgent, c.SSHCertificatePath, c.SSHPassword = "", false, "", "p"
		}},
		{"the agent over a stored key", "{ssh_agent: true}", nil, func(c *config.ConnectionConfig) {
			c.SSHKeyPath, c.SSHKeyPassphrase, c.SSHAgent = "", "", true
		}},
		// A password of before does not go to a node that only the agent logs in to.
		{"the agent over a stored password", "{ssh_agent: true}", func(c *config.ConnectionConfig) {
			c.SSHKeyPath, c.SSHKeyPassphrase, c.SSHPassword = "", "", "old-secret"
		},
			func(c *config.ConnectionConfig) { c.SSHPassword, c.SSHAgent = "", true }},
		{"the agent over a stored key of the plan", "{ssh_agent: true, ssh_key_path: new.pub}", func(c *config.ConnectionConfig) { c.SSHKeyPath, c.SSHPrivateKey = "", "PEM" },
			func(c *config.ConnectionConfig) {
				c.SSHPrivateKey, c.SSHKeyPassphrase, c.SSHAgent, c.SSHKeyPath = "", "", true, "new.pub"
			}},
		{"only a certificate, the stored key", "{ssh_certificate_path: new-cert}", nil, func(c *config.ConnectionConfig) { c.SSHCertificatePath = "new-cert" }},
		{"only a certificate, the stored agent", "{ssh_certificate_path: new-cert}", agentLogin, func(c *config.ConnectionConfig) { c.SSHCertificatePath = "new-cert" }},
		// The escalation belongs to the user, and so does its password.
		{"another user, the stored key", "{ssh_user: ops}", nil, func(c *config.ConnectionConfig) {
			c.SSHUser, c.Become, c.BecomeMethod, c.BecomePassword = "ops", false, "", ""
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
			had := stored
			if tt.stored != nil {
				tt.stored(&had)
			}
			inst.Nodes["w2"].Node.Connection = had
			want := had
			tt.want(&want)
			decom, _, err := resolveDecommission(loadPlan(t, `metadata: {region: eu}
inventory:
  bastions:
    - {name: us-east, host: 192.0.2.1, ssh_user: jump, ssh_password: b}
    - {name: new, host: 192.0.2.2, ssh_user: jump, ssh_password: b}
  masters: [{host: 10.9.0.1, hostname: s1}]
  decommission: [{hostname: w2, connection: `+tt.entry+"}]\n"), inst)
			if err != nil {
				t.Fatal(err)
			}
			got := decom[0].Connection
			if got.Bastion == nil || *got.Bastion != *want.Bastion {
				t.Errorf("bastion %v, want %s", got.Bastion, *want.Bastion)
			}
			got.Bastion, want.Bastion = nil, nil
			if got != want {
				t.Errorf("got  %+v\nwant %+v", got, want)
			}
		})
	}
}

// A node was installed without a check of its key. The entry names another
// way and asks for the check: the wrong machine at the end of that way is
// refused before the login.
func TestDecommission_StrictOfTheEntry(t *testing.T) {
	right, wrong := startNode(t, "w2", "x"), startNode(t, "w5", "x")
	master := startNode(t, "s1", "x")
	bastion := sshtest.Start(t, sshtest.Options{Password: "b"})
	known := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(known, []byte(sshtest.KnownHostsLine("10.9.0.2", right.HostKey())), 0o600); err != nil {
		t.Fatal(err)
	}
	r := bastionRunner(t, nil, bastionPlan(bastion, "", fmt.Sprintf("{host: 10.1.0.11, hostname: s1, connection: {bastion: us-east, forward_port: %d}}", master.Port))+
		fmt.Sprintf("  decommission: [{hostname: w2, connection: {bastion: us-east, forward_port: %d, host_key_checking: strict, known_hosts_file: %q}}]\n",
			wrong.Port, filepath.ToSlash(known)))
	inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
	c := &inst.Nodes["w2"].Node.Connection
	c.SSHUser, c.SSHPassword, c.HostKeyChecking = "root", "x", config.HostKeyOff
	decom, _, err := resolveDecommission(r.plan, inst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.createConnector(&decom[0].NodeConfig); err == nil || !strings.Contains(err.Error(), "host key") {
		t.Errorf("the wrong machine: %v", err)
	}
	if n := wrong.Logins.Load(); n != 0 {
		t.Errorf("%d logins at the wrong machine", n)
	}
}

// Two entries that lead to one machine would uninstall it twice, and leave
// the other one as it is.
func TestDecommission_TwoNodesAtOneAddress(t *testing.T) {
	name := func(s string) *string { return &s }
	tests := []struct {
		name, w2, w3 string
		w3Host       string
		wantErr      bool
	}{
		{"the port of the other one", "", ", connection: {bastion: us-east, forward_port: 2202}", "", true},
		{"a port of its own", "", ", connection: {bastion: us-east, forward_port: 2203}", "", false},
		{"the SSH port of the other one", `, connection: {bastion: "", ssh_port: 2203}`, ", connection: {bastion: router, forward_port: 2203}", "", true},
		{"the same host through the bastion", ", connection: {bastion: new}", ", connection: {bastion: new}", "10.9.0.2", true},
		{"the other one is gone", ", unreachable: true", ", connection: {bastion: us-east, forward_port: 2202}", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inst := installedWith(map[string]string{"s1": "master", "w2": "client", "w3": "client"})
			c := &inst.Nodes["w2"].Node.Connection
			c.Bastion, c.ForwardPort = name("us-east"), 2202
			if tt.w3Host != "" {
				inst.Nodes["w3"].Node.Host = tt.w3Host
			}
			for _, order := range []string{
				"{hostname: w2" + tt.w2 + "}, {hostname: w3" + tt.w3 + "}",
				"{hostname: w3" + tt.w3 + "}, {hostname: w2" + tt.w2 + "}",
			} {
				_, _, err := resolveDecommission(loadPlan(t, `metadata: {region: eu}
inventory:
  bastions:
    - {name: us-east, host: 192.0.2.1}
    - {name: new, host: 192.0.2.2, ssh_user: jump, ssh_password: b}
    - {name: router, host: 10.9.0.2}
  masters: [{host: 10.9.0.1, hostname: s1}]
  decommission: [`+order+"]\n"), inst)
				if !tt.wantErr {
					if err != nil {
						t.Error(err)
					}
					continue
				}
				if err == nil || !strings.Contains(err.Error(), "w2") || !strings.Contains(err.Error(), "w3") {
					t.Errorf("got %v", err)
				}
			}
		})
	}
}

// One installed node with two entries, one by its name and one by its host:
// the error says that, and speaks of no other node.
func TestDecommission_OneNodeTwice(t *testing.T) {
	for _, tt := range []struct{ name, entries string }{
		{"by name and by host", "{hostname: w2}, {host: 10.9.0.2}"},
		{"by host and by name", "{host: 10.9.0.2}, {hostname: w2}"},
		{"one of them unreachable", "{hostname: w2, unreachable: true}, {host: 10.9.0.2}"},
		{"with a connection of its own", "{hostname: w2}, {host: 10.9.0.2, connection: {ssh_user: root, ssh_password: x, ssh_port: 2222}}"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inst := installedWith(map[string]string{"s1": "master", "w2": "client", "w3": "client"})
			_, _, err := resolveDecommission(loadPlan(t, `metadata: {region: eu}
inventory:
  masters: [{host: 10.9.0.1, hostname: s1}]
  decommission: [`+tt.entries+"]\n"), inst)
			if err == nil {
				t.Fatal("no error")
			}
			for _, want := range []string{"w2", "10.9.0.2", "the same installed node"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the error does not say %q: %v", want, err)
				}
			}
			if strings.Contains(err.Error(), "the other one") {
				t.Errorf("the error speaks of another node: %v", err)
			}
		})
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
