// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// vmDriver is the name of the VM driver of Norca.
const vmDriver = "vm"

// The values of the VM driver for a pool that does not set them.
const (
	defaultVMReserved   = "10%"
	defaultVMOvercommit = 1.0
)

// vmMaxKillTimeout is the max_kill_timeout of a VM host whose plan has none. The agent
// cuts each kill_timeout at 30 seconds without the key, and a guest can need longer to
// shut down.
const vmMaxKillTimeout = "5m"

// vmSlowShutdown is how long a healthy guest can wait for the request to shut down while a
// storage hangs. A VM that gets less time can be turned off before it knows.
const vmSlowShutdown = time.Minute

// vmPoolNameRe is the rule of the servers for config.pool of a job. No job could name
// another pool.
var vmPoolNameRe = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9._-]{0,126}[a-zA-Z0-9])?$`)

// VMConfig turns the VM driver of Norca on, on nodes that the libvirt block
// prepares.
type VMConfig struct {
	// Hosts and NodePools select the nodes: those in hosts and those in one of the
	// node pools. With neither of them it is all clients that the libvirt block
	// selects.
	Hosts     []string `yaml:"hosts,omitempty" json:"hosts,omitempty"`
	NodePools []string `yaml:"node_pools,omitempty" json:"node_pools,omitempty"`
	// Pools are the directories for the disks of the VMs.
	Pools []VMPool `yaml:"pools,omitempty" json:"pools,omitempty"`
	// ImageCache says where the images are and how much space they take.
	ImageCache *VMImageCache `yaml:"image_cache,omitempty" json:"image_cache,omitempty"`
}

// VMPool is a directory for the disks of VMs.
type VMPool struct {
	Name string `yaml:"name" json:"name"`
	// Path is the directory. The deployer makes it, but never the file system of
	// a missing mount, and it never deletes it.
	Path string `yaml:"path" json:"path"`
	// Reserved stays free: a part of the pool ("10%") or a size ("20GiB").
	Reserved string `yaml:"reserved,omitempty" json:"reserved,omitempty"`
	// Overcommit is how often the rest can be promised to disks.
	Overcommit *float64 `yaml:"overcommit,omitempty" json:"overcommit,omitempty"`
}

// LabelledBlock marks pools "name" { ... } in HCL.
func (VMPool) LabelledBlock() {}

func (c *VMPool) what() string { return "vm.pools[" + c.Name + "]" }

// VMImageCache is where the images of the VMs are on a node.
type VMImageCache struct {
	// Pool names a pool. It can be empty if there is only one.
	Pool    string `yaml:"pool,omitempty" json:"pool,omitempty"`
	MaxSize string `yaml:"max_size,omitempty" json:"max_size,omitempty"`
}

// VMSelects reports whether the node runs the VM driver.
func (p *DeploymentPlan) VMSelects(node *NodeConfig, isMaster bool) bool {
	return p.VM != nil && p.Libvirt != nil && p.Libvirt.DaemonOn() &&
		p.LibvirtSelects(node, isMaster) && (!isMaster || node.ClientSettings != nil) &&
		p.VM.selection().selects(node, isMaster)
}

// selection leaves an arm64 node out of a pool, because the driver takes no VMs there.
func (c *VMConfig) selection() *selection {
	return &selection{block: "vm", hosts: c.Hosts, pools: c.NodePools, unfit: func(n *NodeConfig, isMaster bool) string {
		if why := linuxOnly(n, isMaster); why != "" || n.Arch == "amd64" {
			return why
		}
		return "not amd64"
	}}
}

// MaxKillTimeout is the max_kill_timeout that the deployer writes for a client, "" for
// none: that of its settings, or on a VM host the one for VMs. If extra has the key, the
// deployer writes none, because the agent refuses it twice.
func (p *DeploymentPlan) MaxKillTimeout(node *NodeConfig, isMaster bool) string {
	var cs ClientSettings
	if node.ClientSettings != nil {
		cs = *node.ClientSettings
	}
	if cs.MaxKillTimeout != "" || !p.VMSelects(node, isMaster) || extraNames(cs.Extra, "max_kill_timeout") {
		return cs.MaxKillTimeout
	}
	return vmMaxKillTimeout
}

// KillLimit is the max_kill_timeout that the settings have, in their key or as a text in
// their extra. It is not ok without one, and for one that nobody can read here.
func (c *ClientSettings) KillLimit() (limit time.Duration, ok bool) {
	text := c.MaxKillTimeout
	if text == "" && c.Extra != "" {
		file, diags := hclsyntax.ParseConfig([]byte(c.Extra), "extra", hcl.InitialPos)
		if diags.HasErrors() {
			return 0, false
		}
		body, isBody := file.Body.(*hclsyntax.Body)
		if !isBody || body.Attributes["max_kill_timeout"] == nil {
			return 0, false
		}
		v, diags := body.Attributes["max_kill_timeout"].Expr.Value(nil)
		if diags.HasErrors() || v.IsNull() || !v.IsKnown() || v.Type() != cty.String {
			return 0, false
		}
		text = v.AsString()
	}
	limit, err := time.ParseDuration(text)
	return limit, err == nil
}

// extraNames is extraSetsAttribute for a key that must not come twice: an extra that
// only HCL 1 can read counts if the name is anywhere in it.
func extraNames(extra, name string) bool {
	if _, diags := hclsyntax.ParseConfig([]byte(extra), "extra", hcl.InitialPos); diags.HasErrors() {
		return strings.Contains(extra, name)
	}
	return extraSetsAttribute(extra, name)
}

// Shrinks reports whether the pool has less space for disks than with the
// settings of before. Two settings that cannot be compared count as less.
func (c *VMPool) Shrinks(before *VMPool) bool {
	overcommit := func(c *VMPool) float64 {
		if c.Overcommit == nil {
			return defaultVMOvercommit
		}
		return *c.Overcommit
	}
	reserved := func(c *VMPool) string {
		if c.Reserved == "" {
			return defaultVMReserved
		}
		return c.Reserved
	}
	if overcommit(c) < overcommit(before) {
		return true
	}
	if reserved(c) == reserved(before) {
		return false
	}
	now, nowPart, err1 := parseReserved(reserved(c))
	old, oldPart, err2 := parseReserved(reserved(before))
	return err1 != nil || err2 != nil || nowPart != oldPart || now > old
}

// parseReserved reads a part of a pool in percent, or a size in bytes.
func parseReserved(text string) (value float64, isPart bool, err error) {
	number, isPart := strings.CutSuffix(text, "%")
	if !isPart {
		size, err := parseVMSize(text)
		return float64(size), false, err
	}
	value, err = strconv.ParseFloat(number, 64)
	if err != nil || !(value >= 0 && value < 100) {
		return 0, true, errors.New("not a part below 100%")
	}
	return value, true, nil
}

// parseVMSize reads a size as the VM driver does, which takes no space around it.
func parseVMSize(text string) (int64, error) {
	if strings.TrimSpace(text) != text {
		return 0, errors.New("a space before or after the size")
	}
	return ParseByteSize(text)
}

// validateVM checks the vm block without a connection.
func (p *DeploymentPlan) validateVM() error {
	c := p.VM
	switch {
	case c == nil:
		return nil
	case p.Libvirt == nil:
		return errors.New("vm needs the libvirt block, which installs libvirt and QEMU")
	case !p.Libvirt.DaemonOn():
		return errors.New("vm needs libvirt.daemon")
	case len(c.Pools) == 0:
		return errors.New("vm.pools: name at least one directory for the disks of the VMs")
	}
	errs := p.validateVMHosts()
	names := map[string]bool{}
	for i := range c.Pools {
		pool := &c.Pools[i]
		if !vmPoolNameRe.MatchString(pool.Name) {
			errs = append(errs, fmt.Errorf("vm.pools[%d]: name %q must have 1 to 128 letters, digits, '.', '_' or '-', with a letter or a digit at the start and at the end", i, pool.Name))
			continue
		}
		if names[pool.Name] {
			errs = append(errs, fmt.Errorf("vm.pools[%d]: the name %q is given twice", i, pool.Name))
			continue
		}
		names[pool.Name] = true
		errs = append(errs, p.validateVMPool(pool, c.Pools[:i])...)
	}
	errs = append(errs, c.validateImageCache(names))
	return errors.Join(errs...)
}

func (p *DeploymentPlan) validateVMHosts() []error {
	if err := p.validateHosts("vm", p.VM.Hosts); err != nil {
		return []error{fmt.Errorf("%w (the machines of node scaling cannot be VM hosts)", err)}
	}
	s := p.VM.selection()
	if err := p.validatePools(s); err != nil {
		return []error{err}
	}
	var errs []error
	var outside []string
	for _, n := range p.libvirtInventory() {
		if !s.names(n.Node) {
			if len(s.pools) > 0 && s.selects(n.Node, n.IsMaster) && !p.LibvirtSelects(n.Node, n.IsMaster) {
				outside = append(outside, NodeKey(n.Node))
			}
			continue
		}
		what := placeOf(n.Node, NodeKey(n.Node))
		switch {
		case n.Node.Platform == "windows":
			errs = append(errs, fmt.Errorf("vm.hosts: %s is a Windows node", what))
		case n.IsMaster && n.Node.ClientSettings == nil:
			errs = append(errs, fmt.Errorf("vm.hosts: %s is a server that runs no client (client_settings)", what))
		case !p.LibvirtSelects(n.Node, n.IsMaster):
			errs = append(errs, fmt.Errorf("vm.hosts: the libvirt block does not select %s", what))
		}
	}
	if len(outside) > 0 {
		errs = append(errs, fmt.Errorf("vm.node_pools: the libvirt block does not select %d of the nodes in these pools (%s). It must select each VM host: name the pools in libvirt.node_pools too",
			len(outside), FewNames(outside)))
	}
	return errs
}

// validateVMPool checks one pool, also against those before it.
func (p *DeploymentPlan) validateVMPool(pool *VMPool, before []VMPool) []error {
	fail := func(format string, args ...any) error {
		return fmt.Errorf("%s: "+format, append([]any{pool.what()}, args...)...)
	}
	var errs []error
	if pool.Reserved != "" {
		if _, _, err := parseReserved(pool.Reserved); err != nil {
			errs = append(errs, fail(`reserved %q must be a part below 100%%, as "10%%", or a size, as "20GiB"`, pool.Reserved))
		}
	}
	if o := pool.Overcommit; o != nil && (!(*o > 0) || math.IsInf(*o, 0)) {
		errs = append(errs, fail("overcommit %v must be a number above 0", *o))
	}
	if err := checkOwnPlace(pool.Path); err != nil {
		return append(errs, fail("path: %w", err))
	}
	for i := range before {
		if rel := DirRelation(pool.Path, before[i].Path); rel != "" {
			errs = append(errs, fail("path: %s %s %s, the pool %s", pool.Path, rel, before[i].Path, before[i].Name))
		}
	}
	for _, n := range p.libvirtInventory() {
		if !p.VMSelects(n.Node, n.IsMaster) {
			continue
		}
		for _, d := range p.DirsBesideVMs(n.Node) {
			if rel := DirRelation(pool.Path, d[1]); rel != "" {
				errs = append(errs, fail("path: %s %s %s, the %s of %s", pool.Path, rel, d[1], d[0], placeOf(n.Node, NodeKey(n.Node))))
			}
		}
	}
	return errs
}

// DirRelation is relation for two directories of a Linux node, "" also for one that
// leads nowhere.
func DirRelation(dir, other string) string {
	a, errA := pathParts(dir, false)
	b, errB := pathParts(other, false)
	if errA != nil || errB != nil {
		return ""
	}
	return relation(a, b)
}

// DirsBesideVMs are the directories of a node, each with its name, that a pool must
// stay away from. purge_data deletes some of them, others are closed for the user of
// QEMU, and a job can write or read the disks of all VMs in a host volume.
func (p *DeploymentPlan) DirsBesideVMs(n *NodeConfig) [][2]string {
	c := p.PathsOf(n)
	dirs := [][2]string{
		{"data_dir", c.DataDir}, {"log_dir", c.LogDir}, {"apps_dir", c.AppsDir}, {"config_dir", c.ConfigDir}, {"tls_dir", c.TLSDir},
		{"bin_dir", c.BinDir}, {"cni_bin_dir", c.CNIBinDir}, {"cni_config_dir", c.CNIConfigDir}, {"programs_dir", c.ProgramsDir},
	}
	if n.ClientSettings != nil {
		for _, v := range n.ClientSettings.CustomHostVolumes {
			dirs = append(dirs, [2]string{"host volume " + v.Name, v.Path})
		}
	}
	return slices.DeleteFunc(dirs, func(d [2]string) bool { return d[1] == "" })
}

func (c *VMConfig) validateImageCache(pools map[string]bool) error {
	cache := c.ImageCache
	if cache == nil {
		cache = &VMImageCache{}
	}
	if cache.Pool == "" && len(c.Pools) > 1 {
		return errors.New("vm.image_cache: there are several pools: set pool to the name of the one for the images")
	}
	if cache.Pool != "" && !pools[cache.Pool] {
		return fmt.Errorf("vm.image_cache: vm.pools has no pool %q", cache.Pool)
	}
	if cache.MaxSize != "" {
		if size, err := parseVMSize(cache.MaxSize); err != nil || size == 0 {
			return fmt.Errorf(`vm.image_cache: max_size %q must be a size above 0, as "50GiB"`, cache.MaxSize)
		}
	}
	return nil
}

// vmWarnings are the findings about the VM driver that do not refuse the plan.
func (p *DeploymentPlan) vmWarnings() []string {
	var res, off []string
	hosts := 0
	for _, n := range p.libvirtInventory() {
		switch selected := p.VMSelects(n.Node, n.IsMaster); {
		case selected:
			hosts++
			cs := ClientSettings{}
			if n.Node.ClientSettings != nil {
				cs = *n.Node.ClientSettings
			}
			if limit, ok := cs.KillLimit(); ok && limit < vmSlowShutdown {
				res = append(res, fmt.Sprintf("the max_kill_timeout of %s is %s, and the node is a VM host. If a storage hangs, a guest can need up to a minute until it knows that it has to shut down, and Norca turns the VM off before that. Take a minute or more, or no value, for %s",
					NodeKey(n.Node), limit, vmMaxKillTimeout))
			}
		case n.Node.ClientSettings != nil && slices.Contains(n.Node.ClientSettings.Drivers, vmDriver):
			off = append(off, NodeKey(n.Node))
		}
	}
	if len(off) > 0 {
		res = append(res, fmt.Sprintf("the VM driver is off on %s, although their drivers have it: the vm block turns it on, and it does not select them", strings.Join(off, ", ")))
	}
	if p.VM == nil {
		return res
	}
	if hosts == 0 {
		res = append(res, "vm selects no node")
	}
	if !p.Libvirt.GuestsOff() {
		res = append(res, "vm: libvirt.disable_guests_service is false. While the service libvirt-guests is on, it starts VMs that Norca placed elsewhere, and the VM driver takes no VMs")
	}
	return res
}
