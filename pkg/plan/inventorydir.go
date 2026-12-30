// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// The inventory of a plan may be a directory (inventory.dir) that the plans
// of all regions share:
//
//	<dir>/defaults.*            what the nodes of every region have
//	<dir>/<region>/defaults.*   what the nodes of the region have
//	<dir>/<region>/*            the nodes of the region
//
// A plan reads the directory of its own region only. A file at a place that
// no plan reads is an error: its machines would be left out without a word.

// defaultRegion is the region of a plan that names none.
const defaultRegion = "global"

// defaultsName is the name of a file of defaults, without its extension.
const defaultsName = "defaults"

// inventoryFile is a file of a region. It has the keys of the inventory
// block of a plan, so that a list moves between the two as it is.
type inventoryFile struct {
	Masters      []NodeConfig       `yaml:"masters"`
	Clients      []NodeConfig       `yaml:"clients"`
	Decommission []DecommissionNode `yaml:"decommission"`
	Bastions     []BastionConfig    `yaml:"bastions"`
}

// inventoryDefaults is a file of defaults: what every node has, what the
// nodes of one role have, and the bastions, which are no defaults but belong
// to no single file of nodes.
type inventoryDefaults struct {
	Node    *NodeConfig `yaml:"node"`
	Masters *NodeConfig `yaml:"masters"`
	Clients *NodeConfig `yaml:"clients"`

	Bastions []BastionConfig `yaml:"bastions"`
}

// localPaths are the keys of a node that name a file of the operator
// machine.
var localPaths = [][]string{
	{"connection", "ssh_key_path"},
	{"connection", "ssh_certificate_path"},
	{"connection", "known_hosts_file"},
	{"client_settings", "driver_options", "docker", "auth", "config_file"},
}

// machineKeys are the keys that belong to one machine. In defaults they
// would give every node the same address, or the same port of a bastion.
var machineKeys = [][]string{
	{"host"},
	{"hostname"},
	{"cluster_address"},
	{"connection", "forward_port"},
	{"libvirt", "migration_address"},
	{"storage_devices"},
}

// inventoryReader reads the files of an inventory directory for a plan. The
// paths it takes are relative to the directory.
type inventoryReader struct {
	plan *DeploymentPlan
	dir  string // as the plan has it
}

// loadInventoryDir reads the nodes of the region of the plan from
// inventory.dir. It runs before the defaults of the plan (SetDefaults), so
// a value that is written nowhere gets the default that it gets in a plan
// with its nodes in it.
func (p *DeploymentPlan) loadInventoryDir() error {
	inv := &p.Inventory
	if inv.Dir == "" {
		return nil
	}

	for _, own := range []struct {
		key   string
		count int
	}{
		{"masters", len(inv.Masters)}, {"clients", len(inv.Clients)}, {"decommission", len(inv.Decommission)},
		{"bastions", len(inv.Bastions)},
	} {
		if own.count > 0 {
			return fmt.Errorf("inventory: the plan has dir (%s) and %s: the inventory is in the plan or in the directory, not in both", inv.Dir, own.key)
		}
	}

	r := &inventoryReader{plan: p, dir: inv.Dir}
	region := cmp.Or(p.Metadata.Region, defaultRegion)

	commonFile, common, err := r.commonDefaults(region)
	if err != nil {
		return err
	}

	files, ownFile, own, err := r.regionFiles(region)
	if err != nil {
		return err
	}

	nodes := mergeNodes(childOf(common, "node"), childOf(own, "node"))

	if err := p.keepNodeDefaults(nodes); err != nil {
		return fmt.Errorf("%s: the defaults of the nodes: %w", r.shown(), err)
	}

	if err := r.addBastions(commonFile, common, nodes); err != nil {
		return err
	}

	if err := r.addBastions(ownFile, own, nodes); err != nil {
		return err
	}

	// What the nodes of a role have, from the lowest to the highest: the
	// defaults of all regions, then those of the region.
	masters := mergeNodes(childOf(common, "node"), childOf(common, "masters"), childOf(own, "node"), childOf(own, "masters"))
	clients := mergeNodes(childOf(common, "node"), childOf(common, "clients"), childOf(own, "node"), childOf(own, "clients"))

	for _, file := range files {
		doc, err := r.read(file, reflect.TypeFor[inventoryFile]())
		if err != nil {
			return err
		}

		if err := r.addBastions(file, doc, nodes); err != nil {
			return err
		}

		if err := r.addNodes(file, doc, masters, clients); err != nil {
			return err
		}
	}

	return r.noteDriverOptions(masters, clients)
}

// addNodes adds the nodes of a file of the region to the plan.
func (r *inventoryReader) addNodes(file string, doc, masters, clients *yaml.Node) error {
	inv := &r.plan.Inventory

	for _, role := range []struct {
		name, key string
		defaults  *yaml.Node
		nodes     *[]NodeConfig
	}{
		{RoleMaster, "masters", masters, &inv.Masters},
		{RoleClient, "clients", clients, &inv.Clients},
	} {
		for i, item := range itemsOf(doc, role.key) {
			r.rewritePaths(file, item, localPaths)

			n := NodeConfig{Source: r.entry(file, role.key, i)}
			if err := decodeMerged(r.plan.withClientDefaults(role.name, mergeNodes(role.defaults, item)), &n); err != nil {
				return fmt.Errorf("%s: %w", n.Source, err)
			}

			*role.nodes = append(*role.nodes, n)
		}
	}

	// The defaults are those of the running nodes. A node that leaves takes
	// what its entry does not have from the list of installed nodes.
	for i, item := range itemsOf(doc, "decommission") {
		r.rewritePaths(file, item, localPaths)

		d := DecommissionNode{Source: r.entry(file, "decommission", i)}
		if err := decodeMerged(item, &d); err != nil {
			return fmt.Errorf("%s: %w", d.Source, err)
		}

		inv.Decommission = append(inv.Decommission, d)
	}

	return nil
}

// withClientDefaults puts client_defaults of the plan below the document of
// a node. As in a plan with its nodes in it, a master without
// client_settings gets none, since they would make it a client, and no
// master gets drain_on_shutdown (see masterDrainWarning).
func (p *DeploymentPlan) withClientDefaults(role string, node *yaml.Node) *yaml.Node {
	if p.ClientDefaults == nil || role == RoleMaster && isNull(childOf(node, "client_settings")) {
		return node
	}

	d := *p.ClientDefaults
	// Refused where client_defaults has them (validateCNIKeys), not once
	// more for every node.
	d.CNISubnet, d.CNIPlugins = "", nil

	if role == RoleMaster {
		d.DrainOnShutdown = nil
	}

	return mergeDocuments(mappingNode("client_settings", structNode(reflect.ValueOf(d))), node)
}

// noteDriverOptions keeps the driver options that the nodes of a role have
// from defaults, for the warnings (driverOptionWarnings).
func (r *inventoryReader) noteDriverOptions(masters, clients *yaml.Node) error {
	r.plan.dirDriverOptions = map[string]*DriverOptions{}

	for role, defaults := range map[string]*yaml.Node{RoleMaster: masters, RoleClient: clients} {
		// A master with client_settings of its own gets client_defaults.
		doc := mergeDocuments(mappingNode("client_settings", &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}), defaults)

		var n NodeConfig
		if err := decodeMerged(r.plan.withClientDefaults(role, doc), &n); err != nil {
			return fmt.Errorf("%s: the defaults of the %ss: %w", r.shown(), role, err)
		}

		if n.ClientSettings != nil {
			r.plan.dirDriverOptions[role] = n.ClientSettings.DriverOptions
		}
	}

	return nil
}

// commonDefaults reads the defaults of all regions with the name of their
// file ("" for none), and tests what the directory itself holds: a directory
// for the region, and no file but the defaults. The names are compared with
// the ones that the system lists: it would open "US-East" for "us-east" on
// Windows, and not on Linux.
func (r *inventoryReader) commonDefaults(region string) (file string, defaults *yaml.Node, err error) {
	files, dirs, err := r.list("")
	if err != nil {
		// ~ is another directory for each user, and the list of installed
		// nodes, which they share, keeps paths that begin with dir.
		if strings.HasPrefix(r.dir, "~") && errors.Is(err, fs.ErrNotExist) {
			return "", nil, fmt.Errorf("inventory: %w. ~ is not expanded in inventory.dir: write a path relative to the plan, such as ../inventory", err)
		}

		return "", nil, fmt.Errorf("inventory: %w", err)
	}

	file, others, err := r.splitDefaults("", files)
	if err != nil {
		return "", nil, err
	}

	if len(others) > 0 {
		return "", nil, fmt.Errorf("%s: no plan reads a file here: the nodes belong in the directory of their region, such as %s",
			r.shown(others[0]), r.shown(region, others[0]))
	}

	if !slices.Contains(dirs, region) {
		has := "no directory at all"
		if len(dirs) > 0 {
			has = strings.Join(dirs, ", ")
		}

		return "", nil, fmt.Errorf("inventory: %s has no directory for the region %q (it has %s)", r.dir, region, has)
	}

	defaults, err = r.readDefaults(file)

	return file, defaults, err
}

// regionFiles returns the files of the region with nodes, in the order of
// their names, and its defaults with the name of their file ("" for none).
func (r *inventoryReader) regionFiles(region string) (files []string, defaultsFile string, defaults *yaml.Node, err error) {
	names, dirs, err := r.list(region)
	if err != nil {
		return nil, "", nil, fmt.Errorf("inventory: %w", err)
	}

	// The files of the region itself are read, so a link back to it hides
	// nothing.
	self, err := os.Stat(r.path(region))
	if err != nil {
		return nil, "", nil, fmt.Errorf("inventory: %w", err)
	}

	seen := []os.FileInfo{self}

	for _, dir := range dirs {
		found, err := r.findInventoryFile(filepath.Join(region, dir), &seen)
		if err != nil {
			return nil, "", nil, fmt.Errorf("inventory: %w", err)
		}

		if found != "" {
			return nil, "", nil, fmt.Errorf("%s: a directory below the one of the region is not read: move the file into %s",
				found, r.shown(region))
		}
	}

	defaultsFile, others, err := r.splitDefaults(region, names)
	if err != nil {
		return nil, "", nil, err
	}

	for _, name := range others {
		files = append(files, filepath.Join(region, name))
	}

	defaults, err = r.readDefaults(defaultsFile)

	return files, defaultsFile, defaults, err
}

// splitDefaults takes the file of defaults out of the files of the
// directory at; defaults is "" when it has none.
func (r *inventoryReader) splitDefaults(at string, files []string) (defaults string, others []string, err error) {
	var found []string

	for _, name := range files {
		switch stem := strings.TrimSuffix(name, filepath.Ext(name)); {
		case stem == defaultsName:
			found = append(found, name)
		case strings.EqualFold(stem, defaultsName):
			return "", nil, fmt.Errorf("%s: a file of defaults is named %s, in lower case", r.shown(at, name), defaultsName)
		default:
			others = append(others, name)
		}
	}

	switch len(found) {
	case 0:
		return "", others, nil
	case 1:
		return filepath.Join(at, found[0]), others, nil
	default:
		return "", nil, fmt.Errorf("%s has %s: only one file of defaults can be in a directory", r.shown(at), strings.Join(found, " and "))
	}
}

// readDefaults reads a file of defaults ("" for none), and refuses what no
// node may have from defaults.
func (r *inventoryReader) readDefaults(file string) (*yaml.Node, error) {
	if file == "" {
		return nil, nil
	}

	doc, err := r.read(file, reflect.TypeFor[inventoryDefaults]())
	if err != nil {
		return nil, err
	}

	for _, key := range []string{"client_settings", "server_settings"} {
		if !isNull(childOf(doc, "node", key)) {
			return nil, fmt.Errorf("%s: node.%s: the settings of a role belong in masters or clients: "+
				"a server with client_settings runs jobs, and node is for every server too", r.shown(file), key)
		}
	}

	for _, block := range []string{"node", "masters", "clients"} {
		for _, path := range machineKeys {
			if !isNull(childOf(childOf(doc, block), path...)) {
				return nil, fmt.Errorf("%s: %s.%s: belongs to one machine and cannot be in defaults: write it on the node",
					r.shown(file), block, strings.Join(path, "."))
			}
		}

		r.rewritePaths(file, childOf(doc, block), localPaths)
	}

	if err := checkOneCard(doc); err != nil {
		return nil, fmt.Errorf("%s: %w", r.shown(file), err)
	}

	return doc, nil
}

// read reads a file of the directory, nil when it is empty.
func (r *inventoryReader) read(file string, t reflect.Type) (*yaml.Node, error) {
	data, err := os.ReadFile(r.path(file))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.shown(file), err)
	}

	r.plan.sources.add(r.path(file), data)

	return readDocument(data, FormatOf(file), r.shown(file), t, r.plan.vars)
}

// list returns the names of the inventory files and of the directories in
// the directory at, in order. Names that begin with a dot and other files
// are left out. A link counts as what it leads to. One whose target cannot be
// reached is an error, as there may be machines behind it; directly in the
// inventory directory it may be the directory of another region, which is no
// matter of this plan.
func (r *inventoryReader) list(at string) (files, dirs []string, err error) {
	entries, err := os.ReadDir(r.path(at))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", r.shown(at), err)
	}

	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}

		isDir := e.IsDir()

		if !isDir && !e.Type().IsRegular() {
			info, err := os.Stat(r.path(filepath.Join(at, name)))
			if err != nil {
				if at != "" || isInventoryFile(name) {
					return nil, nil, fmt.Errorf("%s: the target of the link cannot be reached: %w", r.shown(at, name), err)
				}

				continue
			}

			isDir = info.IsDir()
		}

		switch {
		case isDir:
			dirs = append(dirs, name)
		case isInventoryFile(name):
			files = append(files, name)
		}
	}

	return files, dirs, nil
}

// findInventoryFile returns the first inventory file in the directory at or
// below it, "" when there is none. It goes down as list reads a directory:
// filepath.WalkDir follows no link, and the machines behind one would be left
// out without a word. seen are the directories that were looked at, which
// ends a cycle of links.
func (r *inventoryReader) findInventoryFile(at string, seen *[]os.FileInfo) (string, error) {
	info, err := os.Stat(r.path(at))
	if err != nil {
		return "", err
	}

	if slices.ContainsFunc(*seen, func(s os.FileInfo) bool { return os.SameFile(s, info) }) {
		return "", nil
	}

	*seen = append(*seen, info)

	files, dirs, err := r.list(at)
	if err != nil {
		return "", err
	}

	if len(files) > 0 {
		return r.shown(at, files[0]), nil
	}

	for _, dir := range dirs {
		found, err := r.findInventoryFile(filepath.Join(at, dir), seen)
		if err != nil || found != "" {
			return found, err
		}
	}

	return "", nil
}

// isInventoryFile reports whether a file has the extension of a format.
// Its case does not matter: a file that is left out for it would be missed
// by nobody.
func isInventoryFile(name string) bool {
	return slices.Contains([]string{".hcl", ".yaml", ".yml", ".json"}, strings.ToLower(filepath.Ext(name)))
}

// path is where a file of the directory is.
func (r *inventoryReader) path(rel string) string {
	return filepath.Join(r.plan.ResolveLocalPath(r.dir), rel)
}

// shown is a file of the directory in a message: relative to the plan, as
// the dir of the plan is, and with the same slashes on every system.
func (r *inventoryReader) shown(rel ...string) string {
	return filepath.ToSlash(filepath.Join(append([]string{r.dir}, rel...)...))
}

// entry names a node by its place in a file.
func (r *inventoryReader) entry(file, key string, idx int) string {
	return fmt.Sprintf("%s: %s[%d]", r.shown(file), key, idx)
}

// rewritePaths makes the relative paths at the keys of an entry, which are
// relative to the file, relative to the plan, as those of a plan are.
func (r *inventoryReader) rewritePaths(file string, entry *yaml.Node, keys [][]string) {
	for _, path := range keys {
		if v := childOf(entry, path...); v != nil && v.Kind == yaml.ScalarNode && !isNull(v) {
			v.Value = r.planPath(filepath.Dir(file), v.Value)
			v.Tag, v.Style = "!!str", yaml.DoubleQuotedStyle
		}
	}
}

// planPath makes a path that is relative to the directory at relative to the
// plan. It is not made absolute: the list of installed nodes keeps it, and a
// later run from another checkout has to find the key. Only without a
// relative path, as between two drives of Windows, it is absolute.
func (r *inventoryReader) planPath(at, path string) string {
	if path == "" || isHomePath(path) || isRooted(path) {
		return path
	}

	file := filepath.Join(r.dir, at, path)
	if !filepath.IsAbs(r.dir) {
		return filepath.ToSlash(file)
	}

	base, err := physicalDir(r.plan.BaseDir())
	if err != nil {
		return file
	}

	rel, err := filepath.Rel(base, file)
	if err != nil {
		return file
	}

	return filepath.ToSlash(rel)
}

// physicalDir is the absolute path of a directory from which a path with
// ".." leads where the system goes: it counts ".." from the real working
// directory, not from a link that led there.
func physicalDir(dir string) (string, error) {
	if filepath.IsAbs(dir) {
		return dir, nil
	}

	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}

	if wd, err = filepath.EvalSymlinks(wd); err != nil {
		return "", err
	}

	return filepath.Join(wd, dir), nil
}

// isHomePath reports whether a path begins at the home directory of the
// user, which the connection expands.
func isHomePath(path string) bool {
	return path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`)
}

// isRooted reports whether a path is absolute on this system or on another
// one that uses the same inventory.
func isRooted(path string) bool {
	return filepath.IsAbs(path) || path[0] == '/' || os.IsPathSeparator(path[0]) || windowsAbsRe.MatchString(path)
}

// itemsOf are the items of the list of a key.
func itemsOf(doc *yaml.Node, key string) []*yaml.Node {
	list := childOf(doc, key)
	if list == nil || list.Kind != yaml.SequenceNode {
		return nil
	}

	return list.Content
}

// decodeMerged decodes a merged document into a node. The keys and forms
// were tested in the files.
func decodeMerged(doc *yaml.Node, into any) error {
	if isNull(doc) {
		return nil
	}

	return yamlError(doc.Decode(into), nil)
}

// structNode is a struct of the plan as a document, by its YAML keys. Empty
// values are left out, but not what a pointer leads to. The YAML encoder is
// not used: it writes a text with leading tabs or empty lines in a form
// that its own decoder does not read back.
func structNode(v reflect.Value) *yaml.Node {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}
		}

		return structNode(v.Elem())
	case reflect.Struct:
		res := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		addFields(res, v)

		return res
	case reflect.Map:
		res := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		keys := v.MapKeys()
		slices.SortFunc(keys, func(a, b reflect.Value) int { return strings.Compare(a.String(), b.String()) })

		for _, k := range keys {
			res.Content = append(res.Content, textNode(k.String()), structNode(v.MapIndex(k)))
		}

		return res
	case reflect.Slice:
		res := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		for i := range v.Len() {
			res.Content = append(res.Content, structNode(v.Index(i)))
		}

		return res
	case reflect.Bool:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(v.Bool())}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.FormatInt(v.Int(), 10)}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.FormatUint(v.Uint(), 10)}
	case reflect.Float32, reflect.Float64:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: strconv.FormatFloat(v.Float(), 'g', -1, 64)}
	default:
		return textNode(v.String())
	}
}

// addFields adds the fields of a struct to its mapping, those of an inlined
// struct as its own.
func addFields(to *yaml.Node, v reflect.Value) {
	for f, fv := range v.Fields() {
		name, opts, _ := strings.Cut(f.Tag.Get("yaml"), ",")

		switch {
		case f.Anonymous && opts == "inline":
			addFields(to, fv)
		case name == "" || name == "-" || fv.IsZero():
		default:
			to.Content = append(to.Content, textNode(name), structNode(fv))
		}
	}
}

func textNode(s string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Style: yaml.DoubleQuotedStyle, Value: s}
}

func mappingNode(key string, value *yaml.Node) *yaml.Node {
	return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{textNode(key), value}}
}

// withoutDirNodes is the plan as a file has it that is written: the nodes
// and bastions of inventory.dir are not in it, they come from the directory
// again. One that was added to such a plan in memory has no place in either.
func (p *DeploymentPlan) withoutDirNodes() (*DeploymentPlan, error) {
	inv := p.Inventory
	if inv.Dir == "" {
		return p, nil
	}

	added := func(what, source string) error {
		if source != "" {
			return nil
		}

		return fmt.Errorf("the %s was added to a plan whose inventory comes from inventory.dir (%s): write it into a file of the directory",
			what, inv.Dir)
	}

	var errs []error
	for _, nodes := range [][]NodeConfig{inv.Masters, inv.Clients} {
		for i := range nodes {
			errs = append(errs, added("node "+NodeKey(&nodes[i]), nodes[i].Source))
		}
	}

	for i := range inv.Decommission {
		n := &inv.Decommission[i].NodeConfig
		errs = append(errs, added("node "+NodeKey(n), n.Source))
	}

	for i := range inv.Bastions {
		errs = append(errs, added("bastion "+inv.Bastions[i].Name, inv.Bastions[i].Source))
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	res := *p
	res.Inventory = InventoryConfig{Dir: inv.Dir}

	return &res, nil
}
