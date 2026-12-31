// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// The file systems of storage.
const (
	FilesystemXFS  = "xfs"
	FilesystemExt4 = "ext4"
)

// ByIDDir has the links to the disks of a Linux node by their identity: a
// disk keeps its name there, whatever its slot is and whatever name the
// kernel gives it at a boot.
const ByIDDir = "/dev/disk/by-id/"

// DeployerDir is the directory of the deployer on a Linux node.
const DeployerDir = "/var/lib/norca-deployer"

// StorageConfig is a file system that the deployer makes on an empty disk of
// each selected node and mounts. A disk with anything on it is never
// formatted, and there is no option that changes this.
type StorageConfig struct {
	// Name names the file system in the records of the deployer.
	Name string `yaml:"name" json:"name"`
	// Hosts and NodePools select the nodes: those in hosts and those in one of the
	// node pools. With neither of them it is all nodes.
	Hosts     []string `yaml:"hosts,omitempty" json:"hosts,omitempty"`
	NodePools []string `yaml:"node_pools,omitempty" json:"node_pools,omitempty"`
	// Device is the disk, by its identity (ByIDDir). A node can have its own
	// (NodeConfig.StorageDevices).
	Device string `yaml:"device,omitempty" json:"device,omitempty"`
	// Filesystem is xfs (default) or ext4.
	Filesystem string `yaml:"filesystem,omitempty" json:"filesystem,omitempty"`
	// Mount is the directory of the file system.
	Mount string `yaml:"mount" json:"mount"`
	// Adopt mounts a file system that is on the disk already and that the
	// deployer did not make. It is never formatted.
	Adopt bool `yaml:"adopt,omitempty" json:"adopt,omitempty"`
}

// LabelledBlock marks storage "name" { ... } in HCL.
func (StorageConfig) LabelledBlock() {}

// UnmarshalYAML reads an entry and refuses a key it does not have: somebody
// who writes force: true expects something that the deployer does not do.
func (c *StorageConfig) UnmarshalYAML(node *yaml.Node) error {
	if err := knownKeys(node, reflect.TypeFor[StorageConfig](), "storage"); err != nil {
		return err
	}

	type plain StorageConfig

	return node.Decode((*plain)(c))
}

func (c *StorageConfig) what() string { return "storage[" + c.Name + "]" }

func (c *StorageConfig) selection() *selection {
	return &selection{block: c.what(), hosts: c.Hosts, pools: c.NodePools, unfit: linuxOnly}
}

func (p *DeploymentPlan) setStorageDefaults() {
	for i := range p.Storage {
		if p.Storage[i].Filesystem == "" {
			p.Storage[i].Filesystem = FilesystemXFS
		}
	}
}

// StorageOf are the entries of storage that select the node, each with the
// device that it has there.
func (p *DeploymentPlan) StorageOf(n *NodeConfig, isMaster bool) []StorageConfig {
	var res []StorageConfig
	for _, c := range p.Storage {
		if !c.selection().selects(n, isMaster) {
			continue
		}
		if own := n.StorageDevices[c.Name]; own != "" {
			c.Device = own
		}
		res = append(res, c)
	}
	return res
}

var (
	// storageDeviceRe is the name of a link that udev makes: other characters
	// become '_' or \x20 there.
	storageDeviceRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:+=@#-]*$`)
	partitionRe     = regexp.MustCompile(`-part[0-9]+$`)
	// storageMountRe keeps what fstab, /proc/mounts and a shell read in a way
	// of their own out of the path.
	storageMountRe = regexp.MustCompile(`^(/[A-Za-z0-9._@+-]+)+$`)
)

// checkStorageDevice refuses what does not name one whole disk by its
// identity.
func checkStorageDevice(device string) error {
	name, ok := strings.CutPrefix(device, ByIDDir)
	switch {
	case !ok || !storageDeviceRe.MatchString(name):
		return fmt.Errorf("%q is not a name in %s: the disk is given by its identity, because a name such as /dev/sdb can be that of "+
			"another disk after a restart, and /dev/disk/by-path names a slot (ls -l %s shows the names)", device, ByIDDir, ByIDDir)
	case partitionRe.MatchString(name):
		return fmt.Errorf("%s is a partition: the deployer takes whole disks only", device)
	case strings.HasPrefix(name, "dm-name-"):
		return fmt.Errorf("%s is the name of a logical volume, which another one can get: take its link that begins with dm-uuid-LVM-", device)
	case strings.HasPrefix(name, "md-"):
		return fmt.Errorf("%s is a RAID: the deployer takes disks and logical volumes only", device)
	}
	return nil
}

// varDirs are the directories in /var that belong to the system. Others in
// /var, also in these, are the usual place of data.
var (
	varDirs = []string{"/var/lib", "/var/log", "/var/cache", "/var/spool", "/var/opt", "/var/mail", "/var/db", "/var/empty", "/var/local"}
	// closedVarDirs are those in which nothing else belongs either.
	closedVarDirs = []string{"/var/run", "/var/lock", "/var/tmp"}
)

// checkOwnPlace refuses a directory that is no place for files of their own: a file
// system or a pool of VMs. What the node has there is checked on the node.
func checkOwnPlace(dir string) error {
	parts, err := pathParts(dir, false)
	switch {
	case err != nil:
		return fmt.Errorf("%q %w", dir, err)
	case len(parts) == 0:
		return errors.New("/ is the file system of the system")
	case path.Clean(dir) != dir:
		return fmt.Errorf("write %q as %s", dir, path.Clean(dir))
	case !storageMountRe.MatchString(dir):
		return fmt.Errorf("the names in %q can have only letters, digits, '.', '_', '-', '+' and '@'", dir)
	}
	for _, d := range slices.Concat(SystemDirs(false), varDirs, closedVarDirs) {
		other, err := pathParts(d, false)
		if err != nil {
			return err
		}
		rel := relation(parts, other)
		if rel == "" || rel == relInside && (d == "/var" || slices.Contains(varDirs, d)) {
			continue
		}
		return fmt.Errorf("%s %s %s, a directory of the system", dir, rel, d)
	}
	own, err := pathParts(DeployerDir, false)
	if err != nil {
		return err
	}
	if rel := relation(parts, own); rel != "" {
		return fmt.Errorf("%s %s %s, the directory of the deployer", dir, rel, DeployerDir)
	}
	return nil
}

// CheckStorage says whether a plan can have these entries together on a node, each with the
// device of that node.
func CheckStorage(entries []StorageConfig) error {
	p := &DeploymentPlan{Storage: slices.Clone(entries), Inventory: InventoryConfig{Clients: []NodeConfig{{Source: "the node", Platform: "linux"}}}}
	return p.validateStorage()
}

// validateStorage checks the storage block without a connection.
func (p *DeploymentPlan) validateStorage() error {
	names := map[string]bool{}
	for i := range p.Storage {
		c := &p.Storage[i]
		if !nodeLabelRe.MatchString(c.Name) {
			return fmt.Errorf("storage[%d]: name %q must be letters, digits, '_' or '-'", i, c.Name)
		}
		if names[c.Name] {
			return fmt.Errorf("storage[%d]: the name %q is given twice", i, c.Name)
		}
		names[c.Name] = true
		if err := p.validateStorageHosts(c); err != nil {
			return err
		}
		if c.Filesystem != FilesystemXFS && c.Filesystem != FilesystemExt4 {
			return fmt.Errorf("%s: filesystem %q must be %s or %s", c.what(), c.Filesystem, FilesystemXFS, FilesystemExt4)
		}
		if err := checkOwnPlace(c.Mount); err != nil {
			return fmt.Errorf("%s: mount: %w", c.what(), err)
		}
		if c.Device != "" {
			if err := checkStorageDevice(c.Device); err != nil {
				return fmt.Errorf("%s: device: %w", c.what(), err)
			}
		}
	}
	for i := range p.Inventory.Masters {
		if err := p.validateNodeStorage(RoleMaster, &p.Inventory.Masters[i]); err != nil {
			return err
		}
	}
	for i := range p.Inventory.Clients {
		if err := p.validateNodeStorage(RoleClient, &p.Inventory.Clients[i]); err != nil {
			return err
		}
	}
	return nil
}

// validateStorageHosts refuses an entry for a node that cannot have it.
func (p *DeploymentPlan) validateStorageHosts(c *StorageConfig) error {
	if err := p.validateHosts(c.what(), c.Hosts); err != nil {
		return fmt.Errorf("%w (the machines of node scaling cannot have storage)", err)
	}
	s := c.selection()
	if err := p.validatePools(s); err != nil {
		return err
	}
	if len(s.hosts) == 0 && len(s.pools) == 0 && p.NodeScaling != nil && p.NodeScaling.Enabled {
		return fmt.Errorf("%s: without hosts and node_pools the entry is for all nodes, and the machines of node scaling cannot have storage. Name the nodes in hosts, or their pools in node_pools", c.what())
	}
	for _, n := range p.libvirtInventory() {
		if n.Node.Platform == "windows" && s.selects(n.Node, n.IsMaster) {
			return fmt.Errorf("%s: %s is a Windows node, and storage is for Linux nodes only. Name the Linux nodes in hosts, or their pools in node_pools", c.what(), placeOf(n.Node, NodeKey(n.Node)))
		}
	}
	return nil
}

// validateNodeStorage checks what one node gets.
func (p *DeploymentPlan) validateNodeStorage(role string, n *NodeConfig) error {
	what := placeOf(n, role+" "+NodeKey(n))
	entries := p.StorageOf(n, role == RoleMaster)
	for _, name := range slices.Sorted(maps.Keys(n.StorageDevices)) {
		if !slices.ContainsFunc(p.Storage, func(c StorageConfig) bool { return c.Name == name }) {
			return fmt.Errorf("%s: storage_devices: storage has no entry %s", what, shownKey(name, n.StorageDevices[name]))
		}
		if !slices.ContainsFunc(entries, func(c StorageConfig) bool { return c.Name == name }) {
			return fmt.Errorf("%s: storage_devices.%s: the entry does not select this node (hosts, node_pools)", what, name)
		}
		if err := checkStorageDevice(n.StorageDevices[name]); err != nil {
			return fmt.Errorf("%s: storage_devices.%s: %w", what, name, err)
		}
	}
	for i := range entries {
		c := &entries[i]
		if c.Device == "" {
			return fmt.Errorf("%s: %s has no device for this node: set device of the entry, or storage_devices.%s of the node", what, c.what(), c.Name)
		}
		for j := range entries[:i] {
			o := &entries[j]
			if o.Device == c.Device {
				return fmt.Errorf("%s: %s and %s have the same device %s", what, o.what(), c.what(), c.Device)
			}
			if o.Mount == c.Mount || strings.HasPrefix(c.Mount, o.Mount+"/") || strings.HasPrefix(o.Mount, c.Mount+"/") {
				return fmt.Errorf("%s: the mounts of %s (%s) and %s (%s) are in each other", what, o.what(), o.Mount, c.what(), c.Mount)
			}
		}
	}
	return nil
}
