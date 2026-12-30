// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"cmp"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/bacanoo-io/norca-deployer/internal/engine"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// An apply closes the directories of the plan for all users but root, and purge_data deletes
// some of them. So a directory of a node goes into the plan only when it is one of Norca alone.
// notOwn decides that for all of them, by what the machine says is in the directory. Its name
// decides nothing.

// ownDirs is what a node says of the directories that its agent uses, and what the agent has there.
type ownDirs struct {
	windows bool
	// files are the values of the configuration, of which some are files, and trees the
	// directories that nobody has to look into: those that the agent fills alone, and the mounts of
	// the storage of a plan.
	files, trees []string
	// logs are the log files, also those that were rotated, and other files with a name that
	// only a pattern has.
	logs []logFiles
	// others are the paths that make no directory one of Norca, whatever else is in it.
	others []otherPath
	// answers are those of the machine, by the key of the directory.
	answers map[string]*dirAnswer
}

// otherPath is a path that the agent only uses: a host volume, which has the files of the jobs,
// a file of Consul or Vault, or the backups. has is what a directory with it has, for a text.
type otherPath struct{ path, has string }

// logFiles are the files with a name in a directory.
type logFiles struct {
	dir  string
	name *regexp.Regexp
}

// dirAnswer is what a machine says of a directory.
type dirAnswer struct {
	// real is the place that it leads to without links, "" when nobody can say it.
	real string
	// names are all that is in it, when listed is true. A directory that is missing has none.
	names  []dirEntry
	listed bool
	// asked says that the machine had to list it, and not only to say where it is.
	asked bool
}

// dirEntry is a name in a directory. dir says that it is a directory and no link.
type dirEntry struct {
	name string
	dir  bool
}

// dirsOf is what the agent of a node has on it.
func dirsOf(n *Node, tree *yaml.Node) *ownDirs {
	full := func(p string) string { return fullPath(n.Service.dir, p) }
	o := &ownDirs{windows: n.Platform == "windows", answers: map[string]*dirAnswer{}}
	at := agentDirs(n, tree)

	o.files = append(o.files, n.Service.Program)
	for _, f := range n.Config {
		o.files = append(o.files, f.Path)
	}
	for i := 0; tree != nil && i+1 < len(tree.Content); i += 2 {
		block := tree.Content[i].Value
		paths := slices.DeleteFunc(scalarsOf(tree.Content[i+1]), func(s string) bool { return !isFullPath(s) })
		if block != "consul" && block != "vault" {
			o.files = append(o.files, paths...)
			continue
		}
		// Consul or Vault itself can read the files of its block, as another user.
		for _, key := range []string{"ca_file", "ca_path", "cert_file", "key_file"} {
			if p := valueOf(tree, block, key); p != "" && !isFullPath(p) {
				paths = append(paths, full(p))
			}
		}
		for _, p := range paths {
			o.others = append(o.others, otherPath{p, p + ", which the " + block + " block names for another program"})
		}
	}
	for _, key := range []string{"ca_file", "cert_file", "key_file", "distrusted_ca_file"} {
		o.files = append(o.files, withCopies(full(valueOf(tree, "tls", key)))...)
	}
	// What the deployer writes can be in its default directories from an earlier plan. In any other
	// directory a file with such a name can be the certificate of another program.
	usual := usualDirs(o.windows)
	o.files = append(o.files, joinDir(usual.ConfigDir, "norca.hcl"))
	for _, name := range engine.TLSFiles() {
		o.files = append(o.files, withCopies(joinDir(usual.TLSDir, name))...)
	}

	for _, name := range []string{"server", "client", "alloc", "plugins"} {
		o.trees = append(o.trees, joinDir(at.DataDir, name))
	}
	if o.windows {
		o.trees = append(o.trees, joinDir(at.DataDir, "deployer")) // of the calls of the deployer
	}
	for _, key := range [][]string{{"plugin_dir"}, {"client", "state_dir"}, {"client", "alloc_dir"}, {"server", "data_dir"}, {"server", "autoscaler", "plugin_dir"}} {
		o.trees = append(o.trees, full(valueOf(tree, key...)))
	}
	// A file system of the deployer is there because of an earlier plan, whatever is on it.
	for _, e := range n.Storage {
		o.trees = append(o.trees, e.Mount)
	}
	// logrotate puts a number or a day behind the name.
	log := func(dir, pattern string) {
		o.logs = append(o.logs, logFiles{dir, regexp.MustCompile("^" + pattern + `([.-]\d[\d.-]*)?(\.(gz|bz2|xz|zst))?$`)})
	}
	// The CA of a former backup destination stays on a server until the next apply.
	o.logs = append(o.logs, logFiles{usual.TLSDir, regexp.MustCompile("^" + strings.Replace(regexp.QuoteMeta(engine.BackupCAFile("NAME")), "NAME", ".+", 1) + "$")})
	for _, p := range []string{full(valueOf(tree, "log_file")), joinDir(usual.LogDir, "norca.log")} {
		if p != "" {
			name := cmp.Or(nameOf(p), "norca.log") // as the agent does it
			ext := path.Ext(name)
			// The agent puts the time before the end of the name.
			log(dirOf(p), regexp.QuoteMeta(strings.TrimSuffix(name, ext))+`(-\d+)?`+"("+regexp.QuoteMeta(ext)+`|\.log)`)
		}
	}
	if p := full(valueOf(tree, "server", "secrets", "audit_file")); p != "" {
		// The agent puts the time in UTC behind the name, with all digits of the second.
		log(dirOf(p), regexp.QuoteMeta(nameOf(p))+`(\.\d{8}T\d{6}\.\d{9}Z)?`)
	}

	volumes := hostVolumes(tree)
	apps, native := nativeApps(volumes)
	if apps != "" {
		o.trees = append(o.trees, joinDir(apps, "bin"), joinDir(apps, "work"), joinDir(apps, "config"), joinDir(apps, "data"))
	}
	for _, v := range volumes {
		if !native[v.Name] {
			o.others = append(o.others, otherPath{v.Path, "the host volume " + v.Path})
		}
	}
	for _, l := range leavesOf(tree) {
		if l.agent == "server.backup.destination.path" {
			o.others = append(o.others, otherPath{l.node.Value, "the backups of the cluster in " + l.node.Value})
		}
	}
	o.files = slices.DeleteFunc(o.files, func(p string) bool { return p == "" })
	o.trees = slices.DeleteFunc(o.trees, func(p string) bool { return p == "" })
	return o
}

// withCopies is a TLS file with what pki send-ca leaves beside it on a client that was no node of a
// plan.
func withCopies(file string) []string {
	if file == "" {
		return nil
	}
	res := []string{file}
	for _, suffix := range engine.SendCASuffixes() {
		res = append(res, file+suffix)
	}
	return res
}

// usualDirs are the directories that the deployer uses by default.
func usualDirs(windows bool) *config.PathConfig {
	p := &config.DeploymentPlan{}
	p.SetDefaults()
	if windows {
		return p.Paths.Windows
	}
	return p.Paths.Linux
}

// agentDirs are the directories that the agent of a node uses. "" is one that nobody knows.
func agentDirs(n *Node, tree *yaml.Node) config.PathConfig {
	full := func(p string) string { return fullPath(n.Service.dir, p) }
	p := config.PathConfig{BinDir: dirOf(n.Service.Program)}
	if len(n.Config) > 0 { // the arguments have no directory
		p.ConfigDir = dirOf(n.Config[0].Path)
	}
	p.DataDir = full(valueOf(tree, "data_dir"))
	p.LogDir = dirOf(full(valueOf(tree, "log_file")))
	p.TLSDir = dirOf(full(valueOf(tree, "tls", "ca_file")))
	p.AppsDir, _ = nativeApps(hostVolumes(tree))
	p.CNIBinDir, p.CNIConfigDir = valueOf(tree, "client", "cni_path"), valueOf(tree, "client", "cni_config_dir")
	if n.Platform != "windows" { // the agent has the same directory there, which is none of Windows
		p.CNIBinDir = cmp.Or(p.CNIBinDir, agentKeyAt("client.cni_path").value.Value)
		p.CNIConfigDir = cmp.Or(p.CNIConfigDir, agentKeyAt("client.cni_config_dir").value.Value)
	}
	separator := ":"
	if isWindowsPath(p.CNIBinDir) {
		separator = ";"
	}
	p.CNIBinDir, _, _ = strings.Cut(p.CNIBinDir, separator)
	return p
}

// hostVolumes are the volumes of a client by its configuration.
func hostVolumes(tree *yaml.Node) []config.HostVolumeConfig {
	var res []config.HostVolumeConfig
	for _, l := range leavesOf(tree) {
		name, ok := strings.CutPrefix(l.path, "client.host_volume.")
		if !ok {
			continue
		}
		name = strings.TrimSuffix(name, strings.TrimPrefix(l.agent, "client.host_volume"))
		if len(res) == 0 || res[len(res)-1].Name != name {
			res = append(res, config.HostVolumeConfig{Name: name})
		}
		switch v := &res[len(res)-1]; l.agent {
		case "client.host_volume.path":
			v.Path = l.node.Value
		case "client.host_volume.read_only":
			v.ReadOnly = l.node.Value == "true"
		}
	}
	return slices.DeleteFunc(res, func(v config.HostVolumeConfig) bool { return v.Path == "" })
}

// nativeApps finds the volumes of native_app_volumes: four directories of one, which is dir.
// Without all four there is none.
func nativeApps(volumes []config.HostVolumeConfig) (dir string, found map[string]bool) {
	found = map[string]bool{}
	for _, v := range volumes {
		name, ok := strings.CutPrefix(v.Name, "native-apps-")
		if !ok {
			continue
		}
		dir = cmp.Or(dir, dirOf(v.Path))
		if slices.Contains([]string{"bin", "work", "config", "data"}, name) && v.Path == joinDir(dir, name) && v.ReadOnly == (name == "config") {
			found[v.Name] = true
		}
	}
	if len(found) != 4 {
		return "", nil
	}
	return dir, found
}

// notOwn says why a directory is not known as one of Norca alone, "" if it is one. Everything
// in it must be known as something of the agent. Links are followed first, because the rights
// that an apply sets go to the place that they lead to.
func (o *ownDirs) notOwn(dir string) string {
	why, _ := o.look(dir)
	return why
}

// look is notOwn, and names a directory that the machine has to list before anybody can say it.
func (o *ownDirs) look(dir string) (why, ask string) {
	a := o.answers[o.key(dir)]
	switch {
	case a == nil || !a.asked:
		return "nobody asked the machine what is in " + dir, dir
	case a.real == "":
		return "the machine does not say what is in " + dir, ""
	}
	at, lead := dir, ""
	if o.isLink(dir) {
		at, lead = a.real, dir+" leads to "+a.real+" by a link, and "
	}
	for _, d := range []string{dir, a.real} {
		if err := config.CheckPurgeDir(d, o.windows); err != nil {
			return lead + err.Error(), ""
		}
	}
	for _, p := range o.others {
		if isIn(p.path, dir) || isIn(o.realOfFile(p.path), a.real) {
			return lead + at + " has " + p.has, ""
		}
	}
	others, ask, listed := o.unknown(dir, a, "", o.known())
	switch {
	case ask != "":
		return "nobody asked the machine what is in " + ask, ask
	case !listed:
		return lead + "the machine does not say what is in " + at, ""
	case len(others) == 1:
		return lead + at + " also has " + others[0] + ", which is not known as one of Norca", ""
	case len(others) > 1:
		slices.Sort(others)
		return lead + at + " also has " + someNodes(others) + ", which are not known as those of Norca", ""
	}
	return "", ""
}

// unknown are the names in a directory that nobody knows as those of the agent, with above
// before them. A directory on the way to a file of the agent can have other files beside it, so
// it is listed too. listed is false when the machine cannot list one of them.
func (o *ownDirs) unknown(dir string, a *dirAnswer, above string, k knownPaths) (names []string, ask string, listed bool) {
	if !a.listed {
		return nil, "", false
	}
	for _, e := range a.names {
		p := joinDir(dir, e.name)
		written, real := o.key(p), o.key(joinDir(a.real, e.name))
		switch {
		case e.name == "lost+found" && e.dir, k.trees[written] || k.trees[real], !e.dir && o.isLog(dir, a.real, e.name):
		case !k.onTheWay[written] && !k.onTheWay[real]:
			names = append(names, shownName(above+e.name))
		case e.dir:
			b := o.answers[written]
			if b == nil || !b.asked {
				return nil, p, true
			}
			more, ask, listed := o.unknown(p, b, above+e.name+"/", k)
			if ask != "" || !listed {
				return nil, ask, listed
			}
			names = append(names, more...)
		}
	}
	return names, "", true
}

// isLog says that a name in a directory, which is also at real, is that of a log file.
func (o *ownDirs) isLog(dir, real, name string) bool {
	return slices.ContainsFunc(o.logs, func(l logFiles) bool {
		at := o.key(o.realOf(l.dir))
		return (at == o.key(dir) || at == o.key(real)) && l.name.MatchString(name)
	})
}

// knownPaths are the keys of the paths of the agent, as they are written and without links.
type knownPaths struct {
	trees map[string]bool
	// onTheWay has the files and the trees, and all directories above them.
	onTheWay map[string]bool
}

func (o *ownDirs) known() knownPaths {
	res := knownPaths{map[string]bool{}, map[string]bool{}}
	both := func(p string) []string { return []string{o.key(p), o.key(o.inRealDir(p))} }
	for _, p := range o.trees {
		for _, k := range both(p) {
			res.trees[k] = true
		}
	}
	for _, p := range slices.Concat(o.files, o.trees) {
		for _, k := range both(p) {
			for ; !res.onTheWay[k]; k = path.Dir(k) {
				res.onTheWay[k] = true
			}
		}
	}
	return res
}

// realOf is a path without links, or as it is written when the machine does not say it.
func (o *ownDirs) realOf(p string) string {
	if a := o.answers[o.key(p)]; a != nil && a.real != "" {
		return a.real
	}
	return p
}

// inRealDir is a path with its directory without links.
func (o *ownDirs) inRealDir(p string) string { return joinDir(o.realOf(dirOf(p)), nameOf(p)) }

// realOfFile is realOf for a path that can be a file. The machine says only of a directory where
// it leads to.
func (o *ownDirs) realOfFile(p string) string {
	if a := o.answers[o.key(p)]; a != nil && a.real != "" {
		return a.real
	}
	return o.inRealDir(p)
}

// isLink says that a directory is another place than its path says.
func (o *ownDirs) isLink(dir string) bool { return o.key(o.realOf(dir)) != o.key(dir) }

// key is a path as others are compared with it.
func (o *ownDirs) key(p string) string {
	if o.windows {
		p = strings.ToLower(strings.ReplaceAll(p, `\`, "/"))
	}
	return path.Clean(p)
}

// shownName is a name of a file in a text. Anybody can give one, also with line breaks.
func shownName(name string) string {
	if strings.ContainsFunc(name, func(c rune) bool { return !unicode.IsPrint(c) || strings.ContainsRune("`<>[]*", c) }) {
		return strconv.Quote(name)
	}
	return name
}

// askAll asks for all that notOwn needs to decide about the directories. ask gets the
// directories to list, and paths of which it only says where they lead to.
func (o *ownDirs) askAll(dirs []string, ask func(list, places []string) ([]*dirAnswer, error)) error {
	var places []string
	for _, p := range o.others {
		places = append(places, p.path, dirOf(p.path))
	}
	for _, p := range slices.Concat(o.files, o.trees) {
		places = append(places, dirOf(p))
	}
	for list := dirs; ; {
		// Each path once, and a list says the place too.
		once := func(paths []string, lists bool) []string {
			var res []string
			for _, p := range paths {
				if a := o.answers[o.key(p)]; isFullPath(p) && (a == nil || lists && !a.asked) {
					o.answers[o.key(p)] = &dirAnswer{asked: lists}
					res = append(res, p)
				}
			}
			return res
		}
		list, places = once(list, true), once(places, false)
		if len(list)+len(places) == 0 {
			return nil
		}
		answers, err := ask(list, places)
		if err != nil {
			return err
		}
		for i, p := range slices.Concat(list, places) {
			a := o.answers[o.key(p)]
			a.real, a.names, a.listed = answers[i].real, answers[i].names, answers[i].listed
		}
		list, places = nil, nil
		for _, d := range dirs {
			if _, more := o.look(d); more != "" {
				list = append(list, more)
			}
		}
	}
}

// nameOf is the last part of a path.
func nameOf(p string) string { return strings.TrimLeft(p[len(dirOf(p)):], `/\`) }
