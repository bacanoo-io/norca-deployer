// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// checker is a NodeChecker of the cluster. connected gets each node that it connects.
func (c *readCluster) checker(connected func(host string)) *NodeChecker {
	nc := NewNodeChecker(c.plan, nil)
	nc.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		if connected != nil {
			connected(n.Host)
		}
		h := c.hosts[n.Host]
		if h == nil {
			return nil, fmt.Errorf("no route to %s", n.Host)
		}
		return h, nil
	}
	return nc
}

// check is one check, which must leave the hosts and the directory of the plan alone and
// print nothing.
func (c *readCluster) check(t *testing.T, nc *NodeChecker) NodeCheck {
	t.Helper()
	before := dirTree(t, c.plan.BaseDir())
	var res NodeCheck
	var err error
	if out := captureStdout(t, func() { res, err = nc.Check(t.Context()) }); out != "" {
		t.Errorf("printed %q", out)
	}
	if err != nil {
		t.Fatal(err)
	}
	sameTree(t, before, dirTree(t, c.plan.BaseDir()))
	for host, h := range c.hosts {
		if h.writes > 0 {
			t.Errorf("%s was written", host)
		}
	}
	return res
}

// addClient puts a client into the plan that no apply installed.
func (c *readCluster) addClient(host, name string) {
	n := c.plan.Inventory.Clients[0]
	n.Host, n.Hostname = host, name
	c.plan.Inventory.Clients = append(c.plan.Inventory.Clients, n)
}

// A check finds on the installed nodes what the command plan finds there.
func TestNodeCheck_InstalledNodes(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	nc := c.checker(nil)
	for _, n := range c.check(t, nc).Nodes {
		if got := counted(n); len(got) > 0 || n.Restart || n.Error != "" {
			t.Errorf("%s after the apply: %q, restart %t, %q", n.Key, got, n.Restart, n.Error)
		}
	}

	const conf = "/etc/norca.d/norca.hcl"
	c.hosts["10.0.0.2"].files[conf] = append(c.hosts["10.0.0.2"].files[conf], "# by hand\n"...)
	c.addClient("10.0.0.9", "new")
	var mu sync.Mutex
	var connected []string
	res := c.check(t, c.checker(func(host string) {
		mu.Lock()
		defer mu.Unlock()
		connected = append(connected, host)
	}))
	slices.Sort(connected)
	if want := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}; !slices.Equal(connected, want) {
		t.Errorf("connected %q, want %q", connected, want)
	}
	if len(res.Nodes) != 3 || len(res.Notes.Refusals) != 0 {
		t.Fatalf("%+v", res)
	}
	if got := counted(nodeOf(t, res.Nodes, "10.0.0.2")); !slices.Equal(got, []string{"update " + conf}) {
		t.Errorf("c1: %q", got)
	}
	if got := counted(nodeOf(t, res.Nodes, "10.0.0.3")); len(got) != 0 {
		t.Errorf("c2: %q", got)
	}
}

// A server that no apply installed is no reason for which an apply stops, and neither is
// one that does not answer: the check says so at the node.
func TestNodeCheck_Servers(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	s2 := c.plan.Inventory.Masters[0]
	s2.Host, s2.Hostname = "10.0.0.8", "s2"
	c.plan.Inventory.Masters = append(c.plan.Inventory.Masters, s2)
	s1 := c.hosts["10.0.0.1"]
	delete(c.hosts, "10.0.0.1")
	res := c.check(t, c.checker(nil))
	c.hosts["10.0.0.1"] = s1
	if len(res.Nodes) != 3 || len(res.Notes.Refusals) != 0 {
		t.Errorf("nodes %+v, refusals %+v", res.Nodes, res.Notes.Refusals)
	}
	if n := nodeOf(t, res.Nodes, "10.0.0.1"); !n.NotReached || !strings.Contains(n.Error, "no route to 10.0.0.1") {
		t.Errorf("s1: %+v", n)
	}
}

// Without an installed node there is nothing to say, which is not that all is well: the
// state of apply is missing on this machine, or no apply ran.
func TestNodeCheck_NothingInstalled(t *testing.T) {
	c := newReadCluster(t, twoClientsPlan)
	var connected atomic.Int32
	nc := c.checker(func(string) { connected.Add(1) })
	_, err := nc.Check(t.Context())
	want := "no node of the plan is in the list of installed nodes (" + filepath.Join(c.plan.BaseDir(), ".norca-deployer", "nodes-eu.json") + "): " +
		"run apply on this machine, or copy the state of the machine that did (.norca-deployer and certs beside the plan)"
	if err == nil || err.Error() != want || connected.Load() != 0 {
		t.Errorf("%d connections, error %v\nwant %s", connected.Load(), err, want)
	}

	// A node whose first apply failed is not installed either.
	store := state.OpenReadOnly(c.plan, nil)
	inst, err := store.LoadInstalled("eu")
	if err != nil {
		t.Fatal(err)
	}
	inst.RecordInstalling(&c.plan.Inventory.Clients[0], config.RoleClient, "v0.2.0", nil)
	rw, err := state.Open(c.plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := rw.SaveInstalled(inst); err != nil {
		t.Fatal(err)
	}
	if _, err := nc.Check(t.Context()); err == nil || err.Error() != want {
		t.Errorf("an unfinished node: %v", err)
	}
}

// The end of the certificate of a node comes from the file that the comparison reads: it is
// read as often as for the command plan, which is once. Those of the files on this machine
// come with it.
func TestNodeCheck_CertificateEnds(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	c.plan.Security.VerifyHTTPSClient = true // so apply makes a certificate for the operator
	c.apply(t)
	reads := map[string]*atomic.Int32{}
	for host, h := range c.hosts {
		n := &atomic.Int32{}
		reads[host] = n
		h.before = func(what string) {
			if strings.HasSuffix(what, "/client.pem") || strings.HasSuffix(what, "/server.pem") {
				n.Add(1)
			}
		}
	}
	res := c.check(t, c.checker(nil))
	for host, h := range c.hosts {
		name := "client.pem"
		if host == "10.0.0.1" {
			name = "server.pem"
		}
		cert, err := parseCertificatePEM(h.files["/etc/norca.d/tls/"+name])
		if err != nil {
			t.Fatal(err)
		}
		if n := nodeOf(t, res.Nodes, host); !n.CertEnd.Equal(cert.NotAfter) {
			t.Errorf("%s: end %s, want %s", host, n.CertEnd, cert.NotAfter)
		}
		if n := reads[host].Load(); n != 1 {
			t.Errorf("%s: the certificate was read %d times", host, n)
		}
	}
	ends := map[string]time.Time{}
	caCert, _, _ := caPaths(c.plan)
	for kind, file := range map[string]string{"cluster_ca": caCert, "local/cli.pem": filepath.Join(c.plan.BaseDir(), "certs", "cli.pem")} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := parseCertificatePEM(data)
		if err != nil {
			t.Fatal(err)
		}
		ends[kind] = cert.NotAfter
	}
	if len(res.Certificates) != len(ends) {
		t.Errorf("certificates %v, want %v", res.Certificates, ends)
	}
	for kind, end := range ends {
		if !res.Certificates[kind].Equal(end) {
			t.Errorf("%s: %s, want %s", kind, res.Certificates[kind], end)
		}
	}
}

// A certificate on this machine that is there and cannot be read is told, or nobody would
// hear of its end. One that does not exist is nothing to tell.
func TestNodeCheck_CertificateFaults(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	c.plan.Security.VerifyHTTPSClient = true // its certificate does not exist yet
	path, _, _ := caPaths(c.plan)
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(c.plan.BaseDir(), "certs", "cli.pem")
	for _, tt := range []struct {
		name  string
		set   func() error
		ends  int
		fault string
	}{
		{"not there", func() error { return nil }, 1, ""},
		{"no certificate", func() error { return os.WriteFile(cli, []byte("half of one"), 0o600) }, 1, cli},
		{"not to be read", func() error { return errors.Join(os.Remove(cli), os.Mkdir(cli, 0o700)) }, 1, cli},
		{"good", func() error { return errors.Join(os.Remove(cli), os.WriteFile(cli, good, 0o600)) }, 2, ""},
	} {
		if err := tt.set(); err != nil {
			t.Fatal(err)
		}
		res := c.check(t, c.checker(nil))
		if len(res.Certificates) != tt.ends || (len(res.CertificateFaults) != 0) != (tt.fault != "") ||
			tt.fault != "" && (len(res.CertificateFaults) != 1 || !strings.Contains(res.CertificateFaults[0], tt.fault)) {
			t.Errorf("%s: %v, %q", tt.name, res.Certificates, res.CertificateFaults)
		}
	}
}

// The reason for which a certificate cannot be read has the path of its file, and no secret.
func TestNodeCheck_CertificateFaultWithoutSecret(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	c.plan.Security.VerifyHTTPSClient = true
	base := c.plan.BaseDir()
	secret := filepath.Base(filepath.Dir(base)) // as if somebody had named a directory so
	c.plan.Consul = &config.ConsulConfig{TokenFile: "consul.token"}
	for name, text := range map[string]string{"consul.token": secret, filepath.Join("certs", "cli.pem"): "half of one"} {
		if err := os.WriteFile(filepath.Join(base, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := c.check(t, c.checker(nil)).CertificateFaults; len(got) != 1 || strings.Contains(got[0], secret) || !strings.Contains(got[0], "cli.pem") {
		t.Errorf("%q has %q", got, secret)
	}
}

// Each file that a check reads once at its start, and that belongs to the user, is looked at
// again at its end. The state of the deployer is not: each apply writes it.
func TestNodeCheck_ChangedFiles(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	base := c.plan.BaseDir()
	cert, key, _ := caPaths(c.plan)
	read := func(path string) string {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(base, name), []byte(text), 0o600); err != nil {
			t.Error(err)
		}
	}
	files := map[string]string{
		"consul.token": "one\n", "docker.json": `{"credsStore":"pass"}`, "hook-ca.pem": read(cert), "hook.pem": read(cert), "hook-key.pem": read(key),
		"backup.pem": pkcs8PEM(t, ecKey(t)), "trusted.pub": publicPEM(t, ecKey(t).Public()), "libvirt.pem": read(cert), "libvirt-key.pem": read(key),
	}
	for name, text := range files {
		write(name, text)
	}
	c.plan.Consul = &config.ConsulConfig{TokenFile: "consul.token"}
	c.plan.Inventory.Clients[0].ClientSettings = &config.ClientSettings{Drivers: []string{"docker"}, DriverOptions: &config.DriverOptions{Docker: &config.DockerDriverOptions{Auth: &config.DockerAuthOptions{ConfigFile: "docker.json"}}}}
	c.plan.Admission = &config.AdmissionConfig{Webhooks: []config.AdmissionWebhook{{Name: "policy", URL: "https://policy.internal", CAFile: "hook-ca.pem", CertFile: "hook.pem", KeyFile: "hook-key.pem"}}}
	c.plan.Backup = &config.BackupConfig{Enabled: true, Signing: &config.BackupSigningConfig{KeyFile: "backup.pem", TrustedKeys: []string{"trusted.pub"}}}
	c.plan.Libvirt = &config.LibvirtConfig{Migration: &config.LibvirtMigration{Enabled: true, CACertPath: "libvirt.pem", CAKeyPath: "libvirt-key.pem"}}

	check := func(change func()) NodeCheck {
		t.Helper()
		var once sync.Once
		res, err := c.checker(func(string) { once.Do(change) }).Check(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := check(func() {}); len(res.ChangedFiles) != 0 || len(res.Nodes) != 3 || len(res.Certificates) == 0 {
		t.Fatalf("nothing changed: %+v", res)
	}
	names := append(slices.Sorted(maps.Keys(files)), filepath.Join("certs", filepath.Base(cert)))
	for _, name := range names {
		path := filepath.Join(base, name)
		old := read(path)
		want, nodes := []string{path}, 0
		if name == "libvirt-key.pem" { // a check has no use for the key of a CA
			want, nodes = nil, 3
		}
		if res := check(func() { write(name, old+"\n") }); !slices.Equal(res.ChangedFiles, want) || len(res.Nodes) != nodes || (len(res.Certificates) == 0) != (nodes == 0) {
			t.Errorf("%s: %+v", name, res)
		}
		write(name, old)
	}
	list := filepath.Join(".norca-deployer", "nodes-eu.json")
	if res := check(func() { write(list, read(filepath.Join(base, list))+"\n") }); len(res.ChangedFiles) != 0 || len(res.Nodes) != 3 {
		t.Errorf("the list of the nodes: %+v", res)
	}
	if res := check(func() {
		if err := os.Remove(filepath.Join(base, "consul.token")); err != nil {
			t.Error(err)
		}
	}); !slices.Equal(res.ChangedFiles, []string{filepath.Join(base, "consul.token")}) {
		t.Errorf("a file that is gone: %q", res.ChangedFiles)
	}
}

// addressedCluster is a cluster in which each node lets the others in by the address that
// was read from their interface.
func addressedCluster(t *testing.T) *readCluster {
	t.Helper()
	c := newReadCluster(t, strings.Replace(twoClientsPlan, "security:", "network: {interface_prefix: eth}\ntuning: {apply_firewall_rules: true}\nsecurity:", 1)+
		"    - {host: 10.0.0.4, hostname: c3}\n")
	for host, h := range c.hosts {
		agreeHost(h)
		answerFirst(h, func(cmd string) (string, error, bool) {
			return "2: eth0    inet " + host + "/24 brd 10.0.0.255 scope global eth0\\\n", nil, strings.HasPrefix(cmd, "ip -4 -o addr show")
		})
	}
	c.apply(t)
	return c
}

// A node that is not reached for one check does not make its neighbours differ, although an
// apply at that moment would take it out of their firewalls: the check knows its address
// from before.
func TestNodeCheck_NeighbourNotReached(t *testing.T) {
	c := addressedCluster(t)
	nc := c.checker(nil)
	c.check(t, nc)
	c2 := c.hosts["10.0.0.3"]
	delete(c.hosts, "10.0.0.3")
	defer func() { c.hosts["10.0.0.3"] = c2 }()

	for _, n := range c.check(t, nc).Nodes {
		if got := counted(n); len(got) > 0 || n.Host != "10.0.0.3" && n.Error != "" {
			t.Errorf("%s: %q, %q", n.Key, got, n.Error)
		}
	}

	// A check that never read the address has it from the last apply.
	for _, n := range c.check(t, c.checker(nil)).Nodes {
		if got := counted(n); len(got) > 0 {
			t.Errorf("%s: %q", n.Key, got)
		}
	}

	// When nobody knows it, the check cannot compare these rules, and says so.
	c.changeList(t, olderList)
	res := c.check(t, c.checker(nil))
	const unknown = "unknown firewall rules: the address of c2 is not known, as it was not read"
	for host, want := range map[string][]string{"10.0.0.1": nil, "10.0.0.2": {unknown}, "10.0.0.3": nil, "10.0.0.4": {unknown}} {
		if got := counted(nodeOf(t, res.Nodes, host)); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", host, got, want)
		}
	}
}

// A node that answers the login and then not the question for the address of its interface
// does not make the others differ: neither for the migration of allocation data nor for
// that of VMs.
func TestNodeCheck_NeighbourAddressFails(t *testing.T) {
	for _, tt := range []struct {
		name, plan, question, host string
	}{
		{"of allocation data", strings.Replace(twoClientsPlan, "security:", "network: {interface_prefix: eth}\ntuning: {apply_firewall_rules: true}\nsecurity:", 1) +
			"    - {host: 10.0.0.4, hostname: c3}\n", linuxCards, "10.0.0.3"},
		{"of VMs", strings.NewReplacer("migration: {enabled: true}", "migration: {enabled: true, interface: eth0}", "libvirt:\n", "tuning: {apply_firewall_rules: true}\nlibvirt:\n").Replace(readOnlyPlan) +
			"    - {host: 10.0.0.5, hostname: vm-02, cluster_address: 10.1.0.5}\n    - {host: 10.0.0.6, hostname: vm-03, cluster_address: 10.1.0.6}\n",
			"ip -4 -o addr show dev ", "10.0.0.5"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newReadCluster(t, tt.plan)
			var fails atomic.Bool
			for host, h := range c.hosts {
				agreeHost(h)
				answerFirst(h, func(cmd string) (string, error, bool) {
					if fails.Load() && host == tt.host && strings.HasPrefix(cmd, tt.question) {
						return "", errors.New("the session broke"), true
					}
					if strings.HasPrefix(cmd, "stat -c '%n %G %a' ") {
						return keyStat("libvirt-qemu"), nil, true
					}
					if strings.HasPrefix(cmd, "systemctl is-active --quiet ") && strings.HasSuffix(cmd, " && echo active || true") {
						return "active\n", nil, true
					}
					return "2: eth0    inet " + host + "/24 brd 10.0.0.255 scope global eth0\\\n", nil, strings.HasPrefix(cmd, "ip -4 -o addr show")
				})
			}
			c.apply(t)
			nc := c.checker(nil)
			for _, failing := range []bool{false, true, false} {
				fails.Store(failing)
				nodes := c.check(t, nc).Nodes
				if len(nodes) != len(c.hosts) {
					t.Fatalf("%d nodes", len(nodes))
				}
				for _, n := range nodes {
					if got := counted(n); len(got) > 0 || n.Restart || n.Error != "" && n.Host != tt.host {
						t.Errorf("failing %t: %s: %q, %q", failing, n.Key, got, n.Error)
					}
				}
			}
		})
	}
}

// A node of the plan that no apply installed is no reason to leave the firewalls of the
// others out.
func TestNodeCheck_NewNeighbour(t *testing.T) {
	c := addressedCluster(t)
	c.addClient("10.0.0.9", "new")
	for _, n := range c.check(t, c.checker(nil)).Nodes {
		if got := counted(n); len(got) > 0 || n.Error != "" {
			t.Errorf("%s: %q, %q", n.Key, got, n.Error)
		}
	}
}

// A bastion is asked when a node that is read needs it, and its session ends with the
// check. One that only nodes need that no apply installed is left alone.
func TestNodeCheck_Bastion(t *testing.T) {
	nodes := map[string]*sshtest.Server{}
	bastion := sshtest.Start(t, sshtest.Options{Password: "bastion-pw", Forward: forwardTo(nodes)})
	var most atomic.Int64 // sessions with the bastion while a node is read
	node := sshtest.Start(t, sshtest.Options{Password: "node-pw", Exec: func(string, []byte) (string, string, uint32) {
		for n := int64(bastion.Open()); ; {
			if old := most.Load(); n <= old || most.CompareAndSwap(old, n) {
				return "", "", 0
			}
		}
	}})
	nodes["10.9.0.1:22"] = node
	c := bastionRunner(t, nil, bastionPlan(bastion, ", ssh_user: b, ssh_password: bastion-pw, host_key_checking: \"off\"",
		fmt.Sprintf(`{host: %s, hostname: s1, connection: {ssh_port: %d, ssh_user: u, ssh_password: node-pw, host_key_checking: "off"}}`, node.Host, node.Port),
		`{host: 10.9.0.1, hostname: s2, connection: {bastion: us-east, ssh_user: u, ssh_password: node-pw, host_key_checking: "off"}}`))
	install := func(i int) {
		inst, err := c.store.LoadInstalled("eu")
		if err != nil {
			t.Fatal(err)
		}
		inst.Record(&c.plan.Inventory.Masters[i], config.RoleMaster, "v0.2.0", nil)
		captureStdout(t, func() { err = c.store.SaveInstalled(inst) })
		if err != nil {
			t.Fatal(err)
		}
	}
	nc := NewNodeChecker(c.plan, nil)
	for i, want := range []int64{0, 1} {
		install(i)
		most.Store(0)
		res, err := nc.Check(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Nodes) != i+1 || most.Load() != want {
			t.Errorf("%d nodes, %d sessions with the bastion, want %d and %d", len(res.Nodes), most.Load(), i+1, want)
		}
		for _, n := range res.Nodes {
			if n.NotReached {
				t.Errorf("%s: %s", n.Key, n.Error)
			}
		}
		for end := time.Now().Add(30 * time.Second); bastion.Open()+node.Open() > 0; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("a session is open after the check")
			}
		}
	}
}

// At most five nodes are asked at the same time.
func TestNodeCheck_AtOnce(t *testing.T) {
	text := twoClientsPlan
	for i := range 20 {
		text += fmt.Sprintf("    - {host: 10.0.1.%d, hostname: n%d}\n", i+1, i+1)
	}
	c := appliedCluster(t, text)
	var now, most atomic.Int32
	nc := c.checker(func(string) {
		if n := now.Add(1); n > most.Load() {
			most.Store(n)
		}
		time.Sleep(20 * time.Millisecond)
		now.Add(-1)
	})
	c.check(t, nc)
	if n := most.Load(); n != 5 {
		t.Errorf("%d nodes at once", n)
	}
}

// Whatever ends a check, it leaves nothing behind: no goroutine, no connection and no
// directory (TestMain looks for those).
func TestNodeCheck_LeavesNothing(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	setReadLimit(t, 20*time.Millisecond)
	h := c.hosts["10.0.0.2"]
	hang := make(chan struct{})
	var opened atomic.Int32
	checks := []struct {
		name   string
		before func(what string)
		ctx    func() (context.Context, context.CancelFunc)
	}{
		{"all is well", nil, nil},
		{"a node that hangs", func(what string) {
			if strings.HasSuffix(what, "client.pem") {
				<-hang
			}
		}, nil},
		{"a panic", func(what string) {
			if strings.HasSuffix(what, "client.pem") {
				panic("a test")
			}
		}, nil},
		{"the end of the daemon", func(what string) { time.Sleep(time.Millisecond) }, func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(t.Context(), 5*time.Millisecond)
		}},
	}
	// A question that hangs outlives its check, so what the host does is changed under it.
	var before atomic.Pointer[func(string)]
	h.before = func(what string) {
		if f := before.Load(); *f != nil {
			(*f)(what)
		}
	}
	nc := c.checker(func(string) { opened.Add(1) })
	start := runtime.NumGoroutine()
	for range 5 {
		for _, tt := range checks {
			before.Store(&tt.before)
			ctx, cancel := t.Context(), context.CancelFunc(func() {})
			if tt.ctx != nil {
				ctx, cancel = tt.ctx()
			}
			_, _ = nc.Check(ctx)
			cancel()
		}
	}
	close(hang)
	closed := -int32(len(c.hosts)) // the apply closed each once
	for _, h := range c.hosts {
		closed += h.closed.Load()
	}
	if closed != opened.Load() || closed == 0 {
		t.Errorf("%d connections opened, %d closed", opened.Load(), closed)
	}
	for end := time.Now().Add(20 * time.Second); runtime.NumGoroutine() > start; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			buf := make([]byte, 1<<16)
			t.Fatalf("%d goroutines, %d at the start\n%s", runtime.NumGoroutine(), start, buf[:runtime.Stack(buf, true)])
		}
	}
}

// faultyContext is a context at whose first question the program has a fault.
type faultyContext struct{ context.Context }

func (faultyContext) Err() error { panic("a test with token=abcdefgh1234") }

// A fault of the program itself is an error of the check without a secret, and the check
// closes what it opened.
func TestNodeCheck_Panic(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	_, err := c.checker(nil).Check(faultyContext{context.Background()})
	if err == nil || !strings.HasPrefix(err.Error(), "a fault of norca-deployer: a test with token=") || strings.Contains(err.Error(), "abcdefgh1234") {
		t.Errorf("error %v", err)
	}
	for host, h := range c.hosts {
		if n := h.closed.Load(); n != 2 { // the first time after the apply
			t.Errorf("%s: closed %d times", host, n)
		}
	}
}

// The error of a check has no secret either.
func TestNodeCheck_ErrorWithoutSecret(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	secret := filepath.Base(filepath.Dir(c.plan.BaseDir())) // the error names the list of the nodes with its path
	c.plan.Inventory.Clients[0].Connection.SSHPassword = secret
	if err := os.Remove(filepath.Join(c.plan.BaseDir(), ".norca-deployer", "nodes-eu.json")); err != nil {
		t.Fatal(err)
	}
	_, err := c.checker(nil).Check(t.Context())
	if err == nil || !strings.Contains(err.Error(), "no node of the plan is in the list of installed nodes (") || strings.Contains(err.Error(), secret) {
		t.Errorf("error %v, secret %q", err, secret)
	}
}

// The end of the daemon ends a check at once, also when a node hangs, and is an error: what
// was read until then says nothing.
func TestNodeCheck_Cancelled(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	ctx, cancel := context.WithCancel(t.Context())
	hang := make(chan struct{})
	defer close(hang)
	c.hosts["10.0.0.2"].before = func(string) {
		cancel()
		<-hang
	}
	start := time.Now()
	_, err := c.checker(nil).Check(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error %v", err)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("the check ended after %s", took)
	}
}

// A check has an end, whatever the nodes do: those that are left are not compared.
func TestNodeCheck_Limit(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	hang := make(chan struct{})
	defer close(hang)
	c.hosts["10.0.0.2"].before = func(string) { <-hang }
	nc := c.checker(nil)
	if nc.limit != 24*time.Hour {
		t.Errorf("the limit is %s", nc.limit)
	}
	nc.limit = 300 * time.Millisecond
	res, err := nc.Check(t.Context())
	if err != nil || !res.Stopped {
		t.Fatalf("stopped %t, %v", res.Stopped, err)
	}
	if n := nodeOf(t, res.Nodes, "10.0.0.2"); n.Error == "" {
		t.Errorf("%+v", n)
	}
}

// The daemon says at its start what it lacks, without a connection: the keys of the
// nodes and of their bastions, and the master key.
func TestNodeChecker_Ready(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	set := func(change func(*config.DeploymentPlan)) func() {
		clients, bastions, gossip := slices.Clone(c.plan.Inventory.Clients), c.plan.Inventory.Bastions, c.plan.Security.GossipEncryptionKey
		change(c.plan)
		return func() {
			c.plan.Inventory.Clients, c.plan.Inventory.Bastions, c.plan.Security.GossipEncryptionKey = clients, bastions, gossip
		}
	}
	login := func(l config.ConnectionConfig) func(*config.DeploymentPlan) {
		return func(p *config.DeploymentPlan) {
			p.Inventory.Clients = slices.Clone(p.Inventory.Clients)
			p.Inventory.Clients[0].Connection = l
		}
	}
	for _, tt := range []struct {
		name   string
		change func(*config.DeploymentPlan)
		want   string
	}{
		{"a password", login(config.ConnectionConfig{SSHUser: "root", SSHPassword: "x"}), ""},
		{"no key file", login(config.ConnectionConfig{SSHUser: "root", SSHKeyPath: "keys/none"}), "node c1: failed to read private key file (" + filepath.Join(c.plan.BaseDir(), "keys", "none") + ")"},
		{"no key in the file", login(config.ConnectionConfig{SSHUser: "root", SSHPrivateKey: "no key"}), "node c1: failed to parse private key"},
		{"no login at all", login(config.ConnectionConfig{SSHUser: "root"}), "node c1: no valid authentication method"},
		{"no master key", login(config.ConnectionConfig{SSHUser: "root", SSHPassword: "!enc:v1:aes-gcm:AAAA"}), "node c1: an encrypted secret is configured but no master key is available"},
		{"this machine", login(config.ConnectionConfig{Mode: "local"}), ""},
		{"a node that is not installed", func(p *config.DeploymentPlan) {
			c.addClient("10.0.0.9", "new")
			p.Inventory.Clients[2].Connection = config.ConnectionConfig{SSHUser: "root", SSHKeyPath: "keys/none"}
		}, ""},
		{"no key of the bastion", func(p *config.DeploymentPlan) {
			p.Inventory.Bastions = []config.BastionConfig{{Name: "edge", Host: "10.0.0.7", SSHUser: "root", SSHKeyPath: "keys/edge"}}
			login(config.ConnectionConfig{SSHUser: "root", SSHPassword: "x", Bastion: new("edge")})(p)
		}, "bastion edge: failed to read private key file"},
		{"a bastion that forwards the port by itself", func(p *config.DeploymentPlan) {
			p.Inventory.Bastions = []config.BastionConfig{{Name: "edge", Host: "10.0.0.7", SSHUser: "root", SSHKeyPath: "keys/edge"}}
			login(config.ConnectionConfig{SSHUser: "root", SSHPassword: "x", Bastion: new("edge"), ForwardPort: 2201})(p)
		}, ""},
		{"no master key for the gossip key", func(p *config.DeploymentPlan) { p.Security.GossipEncryptionKey = "!enc:v1:aes-gcm:AAAA" }, "gossip key: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			defer set(func(p *config.DeploymentPlan) {
				for i := range p.Inventory.Masters {
					p.Inventory.Masters[i].Connection.SSHPassword = "x"
				}
				p.Inventory.Clients = slices.Clone(p.Inventory.Clients)
				for i := range p.Inventory.Clients {
					p.Inventory.Clients[i].Connection.SSHPassword = "x"
				}
				tt.change(p)
			})()
			before := dirTree(t, c.plan.BaseDir())
			_, err := c.checker(func(host string) { t.Errorf("connected %s", host) }).Ready()
			sameTree(t, before, dirTree(t, c.plan.BaseDir()))
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("got %v, want %q", err, tt.want)
			}
		})
	}
}

// The state that an apply encrypted needs the master key, and the key of the CA is not
// needed.
func TestNodeChecker_ReadyState(t *testing.T) {
	c := appliedCluster(t, twoClientsPlan)
	for i := range c.plan.Inventory.Masters {
		c.plan.Inventory.Masters[i].Connection.SSHPassword = "x"
	}
	for i := range c.plan.Inventory.Clients {
		c.plan.Inventory.Clients[i].Connection.SSHPassword = "x"
	}
	_, key, _ := caPaths(c.plan)
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	if _, err := c.checker(nil).Ready(); err != nil {
		t.Errorf("without the key of the CA: %v", err)
	}
	for _, n := range c.check(t, c.checker(nil)).Nodes {
		if len(counted(n)) > 0 || n.Error != "" {
			t.Errorf("without the key of the CA: %+v", n)
		}
	}

	store, err := state.Open(c.plan, testVault(t))
	if err != nil {
		t.Fatal(err)
	}
	inst, err := store.LoadInstalled("eu")
	if err != nil {
		t.Fatal(err)
	}
	captureStdout(t, func() { err = store.SaveInstalled(inst) })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.checker(nil).Ready(); err == nil || !strings.Contains(err.Error(), "installed nodes: ") || !strings.Contains(err.Error(), "master key") {
		t.Errorf("without the master key: %v", err)
	}
}
