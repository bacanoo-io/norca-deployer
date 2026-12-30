// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"bytes"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/engine"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

// The files of an import, relative to its directory.
const (
	PlanFile   = "cluster.hcl"
	ReportFile = "IMPORT.md"

	inventoryDir = "inventory"
)

// WriteOptions say where a cluster is written, and have what no node has.
type WriteOptions struct {
	// Dir is the directory, which is new or empty (CheckDir).
	Dir string
	// Vault encrypts the secrets. Nothing is written without it.
	Vault *crypto.Vault
	// Token is the management token, "" for a cluster without ACL.
	Token string
	// CACert and CAKey are the CA that the operator has, as PEM. Without a certificate it is
	// that of the servers.
	CACert, CAKey []byte
	// KnownHosts are the host keys that the logins saw first.
	KnownHosts []byte
	// Proof compares the nodes with the plan in a file and returns what an apply would change.
	// Its error is why there is no comparison, or the end of the import when that was
	// interrupted.
	Proof func(planFile string) (text string, err error)
	// Interrupted says that the import has to end.
	Interrupted func() error
}

// Written is what an import wrote.
type Written struct {
	// NoCAKey is why the directory has no key of the CA, "" when it has it or needs none.
	NoCAKey string
	// Proof is the text of WriteOptions.Proof. NoProof is why there is none.
	Proof, NoProof string
	// LeftOut are the nodes that are not in the plan because nobody could read them.
	LeftOut []string
}

// CheckDir says whether an import can write a directory: it is new or empty, and the one
// above it is there.
func CheckDir(dir string) error {
	dir = filepath.Clean(dir) // the directory above "new/" is not "new"
	info, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if info, err = os.Stat(filepath.Dir(dir)); err == nil && !info.IsDir() {
			err = errors.New("it is no directory")
		}
		if err != nil {
			return fmt.Errorf("the directory above %s: %w", dir, err)
		}
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is no directory", dir)
	}
	if here, err := os.Stat("."); err == nil && os.SameFile(here, info) {
		return errors.New("the current directory cannot be the new one, because an import puts another directory in its place. Go to the directory above and give the name")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("the directory %s is not empty, and an import never writes over a plan. Give a new directory", dir)
	}
	return nil
}

// Write makes the directory of a cluster: the plan, the state of the deployer and the report.
// It is there as a whole or not at all: everything goes into a directory beside it, which gets
// the name at the end. A cluster that cannot be taken over is a *RefusedError.
func Write(c *Cluster, o WriteOptions) (*Written, error) {
	if o.Vault == nil {
		return nil, crypto.ErrNoMasterKey
	}
	dir, err := filepath.Abs(o.Dir)
	if err != nil {
		return nil, err
	}
	if err := CheckDir(dir); err != nil {
		return nil, err
	}
	w := &writer{cluster: c, options: o, res: &Written{}}
	if err := w.refused(); err != nil {
		return nil, err
	}
	if w.plan, w.rest, err = Map(c); err != nil {
		return nil, err
	}
	// Map finds more nodes that cannot be in the plan.
	if err := w.refused(); err != nil {
		return nil, err
	}
	if err := w.authority(); err != nil {
		return nil, err
	}

	if w.dir, err = os.MkdirTemp(filepath.Dir(dir), filepath.Base(dir)+".tmp-*"); err != nil {
		return nil, err
	}
	err = w.write(dir)
	if err == nil {
		err = moveDir(w.dir, dir)
	}
	if err != nil {
		if left := os.RemoveAll(w.dir); left != nil {
			err = errors.Join(err, fmt.Errorf("the unfinished directory is left: %w", left))
		}
		return nil, err
	}
	return w.res, nil
}

// moveDir gives a directory its name, which an empty one can have. That one is removed only when
// it is still empty.
func moveDir(from, to string) error {
	if err := os.Remove(to); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := state.MoveFile(from, to); err != nil {
		return err
	}
	return state.SyncDir(filepath.Dir(to))
}

// writer is one call of Write.
type writer struct {
	cluster *Cluster
	options WriteOptions
	dir     string // the unfinished one
	plan    *config.DeploymentPlan
	rest    []Rest
	res     *Written
	// ca is the certificate of the CA, nil without TLS.
	ca []byte
	// broken is why an apply refuses the plan as it is, nil when it does not.
	broken error
}

// refused looks for what a plan would be wrong with: a server that is missing in the lists of all
// others, and two nodes with one name.
func (w *writer) refused() error {
	var reasons []string
	names := map[string]int{}
	for _, n := range w.cluster.Nodes {
		if !n.Scaled {
			names[n.Name]++
		}
	}
	for _, n := range w.cluster.Nodes {
		switch {
		case names[n.Name] > 1:
			names[n.Name] = 0
			reasons = append(reasons, fmt.Sprintf("the cluster has several nodes with the name %s. Give each agent a name of its own", n.Name))
		case names[n.Name] == 1 && n.Role == RoleServer && n.Error != "":
			reasons = append(reasons, fmt.Sprintf("the server %s was not read: %s. A plan needs all servers, as each node has their list", n.Name, n.Error))
		}
	}
	if err := config.CheckRegion(w.cluster.Region); err != nil {
		reasons = append(reasons, fmt.Sprintf("the region %v. The deployer cannot manage a region with another name", err))
	}
	if len(reasons) > 0 {
		return &RefusedError{reasons}
	}
	return nil
}

// authority decides about the certificate and the key of the CA. A key that nobody can use
// counts as a lost one.
func (w *writer) authority() error {
	o := w.options
	if !w.plan.Security.TLSEnabled {
		if len(o.CACert) > 0 || len(o.CAKey) > 0 {
			return &RefusedError{[]string{"the cluster runs without TLS, and a CA was given. An apply cannot turn TLS on one node after the other. " +
				"Turn it on by hand first, or import the cluster without a CA"}}
		}
		return nil
	}
	for _, n := range w.cluster.Nodes {
		if n.Role == RoleServer && n.CA != "" {
			w.ca = []byte(n.CA)
			break
		}
	}
	if w.ca == nil {
		w.ca = o.CACert
	} else if len(o.CACert) > 0 && !sameCertificate(o.CACert, w.ca) {
		return &RefusedError{[]string{"the certificate of --ca-cert is not that of the CA of the servers"}}
	}
	if w.ca == nil {
		return &RefusedError{[]string{"the servers do not say which file has the CA of the cluster. Give its certificate with --ca-cert"}}
	}
	if len(o.CAKey) == 0 {
		w.res.NoCAKey = "it was not given"
	} else if _, err := pki.ParseCA(w.ca, o.CAKey); err != nil {
		w.res.NoCAKey = "the one that was given cannot be used: " + err.Error()
	}
	if w.res.NoCAKey != "" {
		w.keepCertificates()
	}
	return nil
}

// sameCertificate compares the first certificates of two files, which are those that sign.
func sameCertificate(a, b []byte) bool {
	one, _ := pem.Decode(a)
	other, _ := pem.Decode(b)
	return one != nil && other != nil && bytes.Equal(one.Bytes, other.Bytes)
}

// writePrivate writes a new file that only the user can read, and waits for the disk. Tests put
// one in its place that fails.
var writePrivate = func(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Sync(), f.Close())
}

// write fills the unfinished directory. dir is the name that it gets.
func (w *writer) write(dir string) error {
	p, c := w.plan, w.cluster
	store := state.At(filepath.Join(w.dir, config.StateDirName), w.options.Vault)
	secret := func(path, value string) error {
		_, err := store.WriteSecret(path, value)
		return err
	}
	region := filepath.Join(w.dir, inventoryDir, c.Region)
	for _, d := range []string{store.Dir, region} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	if err := w.encryptLogins(); err != nil {
		return err
	}
	if key := p.Security.GossipEncryptionKey; key != "" {
		if err := secret(store.GossipKeyPath(), key); err != nil {
			return err
		}
		p.Security.GossipEncryptionKey = config.GossipAutoGenerate
	}
	whole, err := copyOf(p)
	if err != nil {
		return err
	}
	whole.SetDefaults()
	if acl := whole.Security.ACL; acl != nil && acl.Enabled && w.options.Token != "" {
		if err := secret(filepath.Join(w.dir, filepath.FromSlash(acl.ManagementTokenOutput)), w.options.Token); err != nil {
			return err
		}
	}
	if w.ca != nil {
		certs := filepath.Join(w.dir, "certs")
		if err := os.Mkdir(certs, 0o700); err != nil {
			return err
		}
		if err := writePrivate(filepath.Join(certs, "norca-ca.pem"), w.ca); err != nil {
			return err
		}
		if w.res.NoCAKey == "" {
			if err := secret(filepath.Join(certs, "norca-ca-key.pem"), string(w.options.CAKey)); err != nil {
				return err
			}
		}
	}
	stores := c.planStores()
	for _, d := range p.Backup.AllDestinations() {
		if d.CAFile == "" {
			continue
		}
		file := filepath.Join(w.dir, filepath.FromSlash(d.CAFile))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			return err
		}
		if err := writePrivate(file, []byte(stores[d.Name].ca)); err != nil {
			return err
		}
	}
	if len(w.options.KnownHosts) > 0 {
		if err := writePrivate(store.KnownHostsPath(), w.options.KnownHosts); err != nil {
			return err
		}
	}
	if err := w.writePlan(whole); err != nil {
		return err
	}
	if err := w.writeInstalled(store, whole); err != nil {
		return err
	}
	if err := w.proof(dir); err != nil {
		return err
	}
	return writePrivate(filepath.Join(w.dir, ReportFile), []byte(w.report()))
}

// proof has the nodes compared with the plan that was written.
func (w *writer) proof(dir string) error {
	switch {
	case w.broken != nil:
		w.res.NoProof = w.broken.Error()
	case w.options.Proof == nil:
		w.res.NoProof = "nobody asked for it"
	default:
		text, err := w.options.Proof(filepath.Join(w.dir, PlanFile))
		if end := w.interrupted(); end != nil {
			return end
		}
		w.res.Proof = text
		if err != nil {
			w.res.NoProof = err.Error()
		}
	}
	// The directory has another name in a moment.
	at := strings.NewReplacer(w.dir, dir, filepath.ToSlash(w.dir), filepath.ToSlash(dir))
	w.res.Proof, w.res.NoProof = at.Replace(w.res.Proof), at.Replace(w.res.NoProof)
	return nil
}

func (w *writer) interrupted() error {
	if w.options.Interrupted == nil {
		return nil
	}
	return w.options.Interrupted()
}

// encryptLogins encrypts the logins of the backup stores, and what the options have to log in
// with. The nodes have the login of the cluster, which goes into the defaults of the inventory
// (planFiles).
func (w *writer) encryptLogins() error {
	c := &w.cluster.Connection
	secrets := []*string{&c.SSHPassword, &c.SSHKeyPassphrase, &c.SSHPrivateKey, &c.BecomePassword}
	for i := range w.plan.Inventory.Bastions {
		b := &w.plan.Inventory.Bastions[i]
		secrets = append(secrets, &b.SSHPassword, &b.SSHKeyPassphrase, &b.SSHPrivateKey)
	}
	if b := w.plan.Backup; b != nil {
		destinations := []*config.BackupDestinationConfig{&b.Destination}
		for i := range b.Destinations {
			destinations = append(destinations, &b.Destinations[i])
		}
		for _, d := range destinations {
			if a := d.Auth; a != nil {
				secrets = append(secrets, &a.AccessKey, &a.SecretKey, &a.SessionToken)
			}
		}
	}
	for _, s := range secrets {
		if *s == "" || strings.HasPrefix(*s, crypto.EncryptedPrefix) {
			continue
		}
		var err error
		if *s, err = w.options.Vault.Encrypt(*s); err != nil {
			return err
		}
	}
	for _, list := range [][]config.NodeConfig{w.plan.Inventory.Masters, w.plan.Inventory.Clients} {
		for i := range list {
			list[i].Connection = *c
			if list[i].Platform == "windows" {
				list[i].Connection.Become = false // there is no sudo
			}
		}
	}
	return nil
}

// writePlan writes the plan and its inventory, and reads them as an apply does. whole is the
// plan with its defaults.
func (w *writer) writePlan(whole *config.DeploymentPlan) error {
	var lost error
	for _, blocks := range []bool{true, false} {
		for name, text := range w.planFiles(blocks) {
			if err := writePrivate(filepath.Join(w.dir, name), []byte(text)); err != nil {
				return err
			}
		}
		loaded, err := config.LoadFromFile(filepath.Join(w.dir, PlanFile))
		if w.broken = err; err != nil {
			continue
		}
		if lost = sameNodes(whole, loaded); lost == nil {
			return nil
		}
	}
	return lost
}

// sameNodes says whether two plans write the same configurations.
func sameNodes(a, b *config.DeploymentPlan) error {
	for _, role := range []struct {
		server    bool
		one, more []config.NodeConfig
	}{{true, a.Inventory.Masters, b.Inventory.Masters}, {false, a.Inventory.Clients, b.Inventory.Clients}} {
		if len(role.one) != len(role.more) {
			return fmt.Errorf("the files of the plan have %d nodes of %d", len(role.more), len(role.one))
		}
		for i := range role.one {
			text := func(p *config.DeploymentPlan, n *config.NodeConfig) string {
				return engine.GenerateNorcaConfig(n, p, storage.ResolveNodePaths(n, p), role.server, engine.GenOptions{})
			}
			if text(a, &role.one[i]) != text(b, &role.more[i]) {
				return fmt.Errorf("the configuration of %s is another one when the plan is read from its files", role.one[i].Hostname)
			}
		}
	}
	return nil
}

// planFiles are the files of the plan with their texts.
func (w *writer) planFiles(blocks bool) map[string]string {
	p := *w.plan
	inv := p.Inventory
	p.Inventory = config.InventoryConfig{Dir: inventoryDir}
	c := w.cluster

	plan := &planWriter{extraBlocks: blocks}
	plan.write(fmt.Sprintf("# The region %s, as norca-deployer import found it. Read %s first.\n\n", c.Region, ReportFile))
	plan.body(reflect.ValueOf(p), "")
	plan.write(w.scaling())

	defaults := &planWriter{}
	defaults.write("# What all nodes have.\n\n")
	defaults.key("node", reflect.ValueOf(config.NodeConfig{Connection: c.Connection}), false, "")
	defaults.key("bastions", reflect.ValueOf(inv.Bastions), false, "")

	node := func(key string, n config.NodeConfig) string {
		n.Connection = config.ConnectionConfig{}
		one := &planWriter{extraBlocks: blocks}
		one.key(key, reflect.ValueOf(n), false, "")
		if n.Platform != "windows" || !c.Connection.Become {
			return one.String()
		}
		return strings.TrimSuffix(one.String(), "}\n") + "  connection {\n    become = false\n  }\n}\n" // the defaults have true
	}
	at := func(name string) string { return filepath.Join(inventoryDir, c.Region, name) }
	res := map[string]string{PlanFile: plan.String(), at("defaults.hcl"): defaults.String()}
	nodes := func(file, head, key string, list []config.NodeConfig) *planWriter {
		one := &planWriter{extraBlocks: blocks}
		one.write(head)
		for _, n := range list {
			one.write("\n" + node(key, n))
		}
		res[at(file)] = one.String()
		return one
	}
	nodes("servers.hcl", "# The servers.\n", "masters", inv.Masters)
	clients := nodes("clients.hcl", "# The clients.\n", "clients", inv.Clients)
	w.res.LeftOut = nil
	for _, n := range c.Nodes {
		if n.Error != "" && !n.Scaled {
			w.res.LeftOut = append(w.res.LeftOut, n.Name)
			clients.write("\n" + commented(n.Name+" was not read: "+n.Error) + commented(node("clients", config.NodeConfig{Host: n.Address, Hostname: n.Name, Platform: n.Platform})))
		}
	}
	res[at("clients.hcl")] = clients.String()
	return res
}

func commented(text string) string {
	var b strings.Builder
	for line := range strings.Lines(strings.TrimRight(text, "\n") + "\n") {
		b.WriteString("# " + line)
	}
	return b.String()
}

// scaling is the section of node scaling as a comment, "" for a cluster without it.
func (w *writer) scaling() string {
	s := w.cluster.Scaling
	if s == nil {
		if !slices.ContainsFunc(w.cluster.Nodes, func(n Node) bool { return n.Scaled }) {
			return ""
		}
		s = &Scaling{}
	}
	ns := &config.NodeScalingConfig{Enabled: true, Namespace: s.Namespace, Validity: s.Validity}
	if s.Boot || s.JoinBinary != "" {
		ns.Machine = &config.NodeMachineConfig{JoinBinary: s.JoinBinary}
		if s.Boot {
			ns.Machine.Install = config.MachineInstallBoot
		}
	}
	one := &planWriter{}
	one.key("node_scaling", reflect.ValueOf(ns), false, "")
	text := "\n" + commented("The cluster has node scaling. "+ReportFile+" says what this section needs before it can be in use.") + commented(one.String())
	if s.TrustDomain != "" {
		text += commented("Its certificates have the SPIFFE trust domain " + s.TrustDomain + ": see security.pki.spiffe.")
	}
	return text
}

// writeInstalled writes the list of the installed nodes, as the applies would have left it.
func (w *writer) writeInstalled(store *state.Store, whole *config.DeploymentPlan) error {
	inst, err := store.LoadInstalled(w.cluster.Region)
	if err != nil {
		return err
	}
	nodes := map[string]*Node{}
	for i := range w.cluster.Nodes {
		if n := &w.cluster.Nodes[i]; !n.Scaled {
			nodes[n.Name] = n
		}
	}
	add := func(list []config.NodeConfig, role string) {
		for i := range list {
			n := nodes[list[i].Hostname]
			inst.RecordImported(&list[i], role, whole.Release.Version, n.Facts, n.ServerID, n.ClientID)
			e := inst.Nodes[config.NodeKey(&list[i])]
			e.Storage, e.Disks = n.Storage, n.Disks
		}
	}
	add(whole.Inventory.Masters, config.RoleMaster)
	add(whole.Inventory.Clients, config.RoleClient)
	return store.SaveInstalled(inst)
}
