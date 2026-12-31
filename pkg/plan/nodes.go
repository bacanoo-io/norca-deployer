// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/hcl/hcl/ast"
	hclparser "github.com/hashicorp/hcl/hcl/parser"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"gopkg.in/yaml.v3"
)

// Default range of the dynamic allocation ports.
const (
	DefaultDynamicPortMin = 20000
	DefaultDynamicPortMax = 32000
)

var (
	metaKeyRe   = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
	nodeLabelRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	portListRe  = regexp.MustCompile(`^[0-9]{1,5}(-[0-9]{1,5})?(,[0-9]{1,5}(-[0-9]{1,5})?)*$`)
	// driverNameRe is a task driver as driver.allowlist lists it (comma
	// separated).
	driverNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	windowsAbsRe = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
)

// builtinDrivers are the task drivers Norca has; another name may be a
// plugin, which validate warns about.
var builtinDrivers = []string{"docker", "exec", "exec2", "java", "qemu", "raw_exec", "vm"}

// masterDrainWarning names the masters that run a client and do not take
// client_defaults.drain_on_shutdown: the drain needs leave_on_interrupt,
// which would also make the server leave Raft on every stop.
func (p *DeploymentPlan) masterDrainWarning() string {
	if p.ClientDefaults == nil || p.ClientDefaults.DrainOnShutdown == nil {
		return ""
	}
	var names []string
	for i := range p.Inventory.Masters {
		if p.Inventory.Masters[i].ClientSettings != nil {
			names = append(names, NodeKey(&p.Inventory.Masters[i]))
		}
	}
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("client_defaults.drain_on_shutdown does not apply to the masters %s, which run a client: "+
		"the drain needs leave_on_interrupt, which would also make their servers leave Raft on every stop", strings.Join(names, ", "))
}

// windowsDrainWarning names the Windows clients with drain_on_shutdown: a
// Windows service has one stop, which an apply restart sends too, so they
// get no leave_on_interrupt and do not drain on shutdown.
func (p *DeploymentPlan) windowsDrainWarning() string {
	var names []string
	for i := range p.Inventory.Clients {
		n := &p.Inventory.Clients[i]
		if strings.EqualFold(n.Platform, "windows") && n.ClientSettings != nil && n.ClientSettings.DrainOnShutdown != nil {
			names = append(names, NodeKey(n))
		}
	}
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("drain_on_shutdown has no effect on the Windows clients %s: a Windows service has a single stop, "+
		"which an apply restart sends too, so the deployer gives them no leave_on_interrupt", strings.Join(names, ", "))
}

// driverWarning names the drivers of the plan that are no built-in driver
// of Norca.
func (p *DeploymentPlan) driverWarning() string {
	var unknown []string
	add := func(cs *ClientSettings) {
		if cs == nil {
			return
		}
		for _, d := range cs.Drivers {
			if !slices.Contains(builtinDrivers, d) && !slices.Contains(unknown, d) {
				unknown = append(unknown, d)
			}
		}
	}
	add(p.ClientDefaults)
	for i := range p.Inventory.Masters {
		add(p.Inventory.Masters[i].ClientSettings)
	}
	for i := range p.Inventory.Clients {
		add(p.Inventory.Clients[i].ClientSettings)
	}
	if p.NodeScaling != nil {
		add(p.NodeScaling.Client)
	}
	if len(unknown) == 0 {
		return ""
	}
	return fmt.Sprintf("drivers: %q are no built-in drivers of Norca (%s): fine for a driver plugin, a typing error otherwise",
		unknown, strings.Join(builtinDrivers, ", "))
}

// DynamicPortRange returns the range of the dynamic allocation ports.
func (p *DeploymentPlan) DynamicPortRange() (int, int) {
	if r := p.Network.DynamicPorts; r != nil {
		return r.Min, r.Max
	}
	return DefaultDynamicPortMin, DefaultDynamicPortMax
}

// applyClientDefaults merges client_defaults into the client settings of the
// clients and of the masters that run a client. The node's own values win:
// strings and numbers when set, map entries by key, lists and blocks when
// given. Booleans are true when either sets them. A master does not take
// drain_on_shutdown (see masterDrainWarning).
//
// The nodes of inventory.dir have them already (withClientDefaults), merged
// where a written false counts. A merge here would make it true again.
func (p *DeploymentPlan) applyClientDefaults() {
	d := p.ClientDefaults
	if d == nil || p.Inventory.Dir != "" {
		return
	}
	merge := func(n *NodeConfig, isMaster bool) {
		if n.ClientSettings == nil {
			if isMaster {
				return // a master without client_settings runs no client
			}
			n.ClientSettings = &ClientSettings{}
		}
		own := n.ClientSettings.DrainOnShutdown
		n.ClientSettings = mergeClientSettings(d, n.ClientSettings)
		if isMaster {
			n.ClientSettings.DrainOnShutdown = own
		}
	}
	for i := range p.Inventory.Masters {
		merge(&p.Inventory.Masters[i], true)
	}
	for i := range p.Inventory.Clients {
		merge(&p.Inventory.Clients[i], false)
	}
}

// UnmarshalYAML reads server settings and refuses a key they do not have: a
// setting that is ignored would be missing from the agent.
func (s *ServerSettings) UnmarshalYAML(node *yaml.Node) error {
	if err := knownKeys(node, reflect.TypeFor[ServerSettings](), "server_settings"); err != nil {
		return err
	}

	type plain ServerSettings

	return node.Decode((*plain)(s))
}

// UnmarshalYAML reads client settings and refuses a key they do not have.
func (c *ClientSettings) UnmarshalYAML(node *yaml.Node) error {
	if err := knownKeys(node, reflect.TypeFor[ClientSettings](), "client settings"); err != nil {
		return err
	}

	type plain ClientSettings

	return node.Decode((*plain)(c))
}

// MergeClientSettings returns n with the defaults d where n has none, as
// client_defaults are merged into the settings of a node.
func MergeClientSettings(d, n *ClientSettings) *ClientSettings { return mergeClientSettings(d, n) }

func mergeClientSettings(d, n *ClientSettings) *ClientSettings {
	r := *n
	str := func(dst *string, def string) {
		if *dst == "" {
			*dst = def
		}
	}
	str(&r.NetworkInterface, d.NetworkInterface)
	str(&r.NodeClass, d.NodeClass)
	str(&r.NodePool, d.NodePool)
	str(&r.Extra, d.Extra)
	str(&r.MaxKillTimeout, d.MaxKillTimeout)
	if r.GCDiskUsageThreshold == 0 {
		r.GCDiskUsageThreshold = d.GCDiskUsageThreshold
	}
	r.EnableRawExec = r.EnableRawExec || d.EnableRawExec
	if len(r.RawExecAllowedDevices) == 0 {
		r.RawExecAllowedDevices = append([]string(nil), d.RawExecAllowedDevices...)
	}
	r.DriverOptions = mergeDriverOptions(d.DriverOptions, r.DriverOptions)
	if len(r.Drivers) == 0 {
		r.Drivers = append([]string{}, d.Drivers...)
	}
	if len(r.HostNetworks) == 0 {
		r.HostNetworks = append([]HostNetworkConfig{}, d.HostNetworks...)
	}
	if len(r.CustomHostVolumes) == 0 {
		r.CustomHostVolumes = append([]HostVolumeConfig{}, d.CustomHostVolumes...)
	}
	if r.NativeAppVolumes == nil {
		r.NativeAppVolumes = d.NativeAppVolumes
	}
	if r.Reserved == nil {
		r.Reserved = d.Reserved
	}
	if r.DrainOnShutdown == nil {
		r.DrainOnShutdown = d.DrainOnShutdown
	}
	if r.AllocMigrate == nil {
		r.AllocMigrate = d.AllocMigrate
	}
	if r.NativeServiceDiscovery == nil {
		r.NativeServiceDiscovery = d.NativeServiceDiscovery
	}
	if r.Usage == nil {
		r.Usage = d.Usage
	}
	if r.Bus == nil {
		r.Bus = d.Bus
	}
	if r.DNS == nil {
		r.DNS = d.DNS
	}
	if len(d.Meta) > 0 {
		meta := map[string]string{}
		maps.Copy(meta, d.Meta)
		maps.Copy(meta, n.Meta)
		r.Meta = meta
	}
	return &r
}

// checkMaxKillTimeout refuses a max_kill_timeout that the agent refuses: one
// that is no Go duration (the agent takes any duration, a negative one too),
// or one that the extra of the same settings sets as well: the agent refuses
// a key that the client block has twice.
func checkMaxKillTimeout(what string, cs *ClientSettings) error {
	if cs.MaxKillTimeout == "" {
		return nil
	}
	if _, err := time.ParseDuration(cs.MaxKillTimeout); err != nil {
		return fmt.Errorf("%s: max_kill_timeout %s is not a duration such as \"30s\"", what, shownName(cs.MaxKillTimeout))
	}
	if extraSetsAttribute(cs.Extra, "max_kill_timeout") {
		return fmt.Errorf("%s: max_kill_timeout is set and its extra sets max_kill_timeout too: "+
			"the client block would have the key twice, which the agent refuses; remove it from extra", what)
	}
	return nil
}

// extraSetsAttribute reports whether the HCL of an extra sets the attribute
// name at its top level, in the block the extra is written into. An extra
// that does not parse sets nothing here.
func extraSetsAttribute(extra, name string) bool {
	if extra == "" {
		return false
	}
	file, diags := hclsyntax.ParseConfig([]byte(extra), "extra", hcl.InitialPos)
	if diags.HasErrors() {
		return false
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return false
	}
	_, ok = body.Attributes[name]
	return ok
}

// checkExtraOptions refuses an extra with the options map of the client: the
// deployer writes one with the drivers, and the agent does not start with
// two. The extra is read as the agent reads it, as HCL 1: the quoted keys of
// an options block are no HCL 2.
func checkExtraOptions(what string, cs *ClientSettings) error {
	file, err := parseHCL([]byte(cs.Extra), hclparser.Parse)
	if err != nil {
		return nil //nolint:nilerr // the agent names the syntax error
	}
	if err := checkTokens(file, false); err != nil {
		return fmt.Errorf("%s: extra: %w", what, err)
	}
	list, ok := file.Node.(*ast.ObjectList)
	if !ok || len(list.Filter("options").Items) == 0 {
		return nil
	}
	return fmt.Errorf("%s: extra sets options, and the deployer writes the options of the client itself (from drivers and "+
		"driver_options): the client block would have them twice, which the agent refuses; remove them from extra", what)
}

// validateCNIKeys refuses cni_subnet and cni_plugins wherever client settings
// set them: the deployer does not apply them, and a plan that is accepted with
// them looks as if it did. client_defaults does not merge them into the nodes,
// so each error names a key that the plan has.
func (p *DeploymentPlan) validateCNIKeys() error {
	var errs []error
	check := func(path string, cs *ClientSettings) {
		if cs == nil {
			return
		}
		refuse := func(key string) {
			errs = append(errs, fmt.Errorf("%s.%s is not supported yet: the deployer does not apply it", path, key))
		}
		if cs.CNISubnet != "" {
			refuse("cni_subnet")
		}
		if len(cs.CNIPlugins) > 0 {
			refuse("cni_plugins")
		}
	}
	check("client_defaults", p.ClientDefaults)
	if ns := p.NodeScaling; ns != nil {
		check("node_scaling.client", ns.Client)
	}
	node := func(list string, i int, n *NodeConfig) {
		path := fmt.Sprintf("inventory.%s[%d].client_settings", list, i)
		if n.Source != "" {
			path = placeOf(n, "") + ": client_settings"
		}
		check(path, n.ClientSettings)
	}
	for i := range p.Inventory.Masters {
		node("masters", i, &p.Inventory.Masters[i])
	}
	for i := range p.Inventory.Clients {
		node("clients", i, &p.Inventory.Clients[i])
	}
	for i := range p.Inventory.Decommission {
		node("decommission", i, &p.Inventory.Decommission[i].NodeConfig)
	}
	return errors.Join(errs...)
}

// validateNodeSettings checks the client settings that end up in norca.hcl
// and the node pools.
func (p *DeploymentPlan) validateNodeSettings() error {
	if r := p.Network.DynamicPorts; r != nil {
		if r.Min < 1024 || r.Max > 65535 || r.Min >= r.Max {
			return fmt.Errorf("network.dynamic_ports: min %d and max %d must be 1024 <= min < max <= 65535", r.Min, r.Max)
		}
		// A task given a port the agent listens on would not start.
		for _, np := range p.norcaPorts() {
			if np.port >= r.Min && np.port <= r.Max {
				return fmt.Errorf("network.dynamic_ports: %d-%d overlaps the Norca port %d (network.ports.%s)", r.Min, r.Max, np.port, np.name)
			}
		}
	}
	if err := p.validateCNIKeys(); err != nil {
		return err
	}
	check := func(what string, cs *ClientSettings) error {
		if cs == nil {
			return nil
		}
		for _, k := range slices.Sorted(maps.Keys(cs.Meta)) {
			if !metaKeyRe.MatchString(k) {
				return fmt.Errorf("%s: meta key %s must be letters, digits, '_', '.' or '-'", what, shownKey(k, cs.Meta[k]))
			}
		}
		if cs.NodeClass != "" && !nodeLabelRe.MatchString(cs.NodeClass) {
			return fmt.Errorf("%s: node_class %s must be letters, digits, '_' or '-'", what, shownName(cs.NodeClass))
		}
		if cs.NodePool != "" && (!nodeLabelRe.MatchString(cs.NodePool) || cs.NodePool == "all") {
			return fmt.Errorf("%s: node_pool %s must be letters, digits, '_' or '-', and not \"all\"", what, shownName(cs.NodePool))
		}
		names := map[string]bool{}
		for _, hn := range cs.HostNetworks {
			if !nodeLabelRe.MatchString(hn.Name) || names[hn.Name] {
				return fmt.Errorf("%s: host network name %q is invalid or used twice", what, hn.Name)
			}
			names[hn.Name] = true
			if (hn.Interface == "") == (hn.CIDR == "") {
				return fmt.Errorf("%s: host network %s needs interface or cidr (one of them)", what, hn.Name)
			}
			if hn.CIDR != "" {
				if _, _, err := net.ParseCIDR(hn.CIDR); err != nil {
					return fmt.Errorf("%s: host network %s: %w", what, hn.Name, err)
				}
			}
			if hn.ReservedPorts != "" && !portListRe.MatchString(hn.ReservedPorts) {
				return fmt.Errorf("%s: host network %s: reserved_ports %q must look like 22,80,8000-8100", what, hn.Name, hn.ReservedPorts)
			}
		}
		if r := cs.Reserved; r != nil {
			if r.CPU < 0 || r.Memory < 0 || r.Disk < 0 {
				return fmt.Errorf("%s: reserved values must not be negative", what)
			}
			if r.ReservedPorts != "" && !portListRe.MatchString(r.ReservedPorts) {
				return fmt.Errorf("%s: reserved.reserved_ports %q must look like 22,80,8000-8100", what, r.ReservedPorts)
			}
		}
		if d := cs.DrainOnShutdown; d != nil && d.Deadline != "" {
			if _, err := time.ParseDuration(d.Deadline); err != nil {
				return fmt.Errorf("%s: drain_on_shutdown.deadline: %w", what, err)
			}
		}
		if m := cs.AllocMigrate; m != nil && m.Mode != "" && !slices.Contains(AllocMigrateModes, m.Mode) {
			return fmt.Errorf("%s: alloc_migrate.mode %q must be auto, direct or relay", what, m.Mode)
		}
		if strings.Contains(cs.Extra, "\x00") {
			return fmt.Errorf("%s: extra contains a NUL byte", what)
		}
		if err := checkMaxKillTimeout(what, cs); err != nil {
			return err
		}
		if err := checkExtraOptions(what, cs); err != nil {
			return err
		}
		for _, d := range cs.Drivers {
			if !driverNameRe.MatchString(d) {
				return fmt.Errorf("%s: drivers: %s is not the name of a driver", what, shownName(d))
			}
		}
		for i, hv := range cs.CustomHostVolumes {
			if !metaKeyRe.MatchString(hv.Name) {
				return fmt.Errorf("%s: custom_host_volumes[%d]: name %q must be letters, digits, '_', '.' or '-'", what, i, hv.Name)
			}
			if !strings.HasPrefix(hv.Path, "/") && !windowsAbsRe.MatchString(hv.Path) {
				return fmt.Errorf("%s: custom_host_volumes[%d] (%s): path %q must be an absolute path", what, i, hv.Name, hv.Path)
			}
		}
		for _, dev := range cs.RawExecAllowedDevices {
			if dev != "*" && !strings.HasPrefix(path.Clean(dev), "/dev/") {
				return fmt.Errorf("%s: raw_exec_allowed_devices: %q is neither \"*\" nor a device path under /dev", what, dev)
			}
		}
		if err := cs.DriverOptions.validate(); err != nil {
			return fmt.Errorf("%s: driver_options.%w", what, err)
		}
		return validateClientBlocks(what, cs)
	}
	if err := check("client_defaults", p.ClientDefaults); err != nil {
		return err
	}
	if ns := p.NodeScaling; ns != nil {
		if err := check("node_scaling.client", ns.Client); err != nil {
			return err
		}
		// A scaled node gets node_scaling.client merged with
		// client_defaults when its template is written.
		if ns.Client != nil && p.ClientDefaults != nil {
			if err := checkMaxKillTimeout("node_scaling.client", mergeClientSettings(p.ClientDefaults, ns.Client)); err != nil {
				return err
			}
		}
	}
	for i := range p.Inventory.Masters {
		m := &p.Inventory.Masters[i]
		what := placeOf(m, "master "+NodeKey(m))
		if err := check(what, m.ClientSettings); err != nil {
			return err
		}
		if m.ClientSettings != nil && m.ClientSettings.DrainOnShutdown != nil {
			return fmt.Errorf("%s: client_settings.drain_on_shutdown is not allowed on a master: "+
				"the drain needs leave_on_interrupt, which would also make its server leave Raft on every stop", what)
		}
	}
	for i := range p.Inventory.Clients {
		c := &p.Inventory.Clients[i]
		if err := check(placeOf(c, "client "+NodeKey(c)), c.ClientSettings); err != nil {
			return err
		}
	}

	seen := map[string]bool{}
	for i, np := range p.NodePools {
		what := fmt.Sprintf("node_pools[%d] (%s)", i, np.Name)
		if !nodeLabelRe.MatchString(np.Name) || np.Name == "all" || np.Name == "default" {
			return fmt.Errorf("%s: name must be letters, digits, '_' or '-', and not \"all\" or \"default\" (Norca's own pools, which it does not let change)", what)
		}
		if seen[np.Name] {
			return fmt.Errorf("%s: listed twice", what)
		}
		seen[np.Name] = true
		for _, k := range slices.Sorted(maps.Keys(np.Meta)) {
			if !metaKeyRe.MatchString(k) {
				return fmt.Errorf("%s: meta key %s is invalid", what, shownKey(k, np.Meta[k]))
			}
		}
	}
	return nil
}

// FormatPortRange formats a range for the firewall ("20000:32000").
func FormatPortRange(min, max int) string {
	return strconv.Itoa(min) + ":" + strconv.Itoa(max)
}
