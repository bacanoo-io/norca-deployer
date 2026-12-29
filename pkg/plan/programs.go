// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// ProgramConfig is a program that is one file, placed on the nodes in
// programs_dir (paths, path_overrides) under its name. The deployer downloads
// it, compares its digest and uploads it; it does not run it.
type ProgramConfig struct {
	// Name is the name of the file on the node, with .exe on Windows.
	Name string `yaml:"name" json:"name"`
	// URL is where the file is (https), File the file on the deployer
	// machine, relative to the plan: one of them. {os}, {arch} and {musl} are
	// replaced (ExpandPlatform).
	URL  string `yaml:"url,omitempty" json:"url,omitempty"`
	File string `yaml:"file,omitempty" json:"file,omitempty"`
	// Extract is the one file to take out of an archive (.tar.gz, .tgz,
	// .zip): its name, or the end of its path there. Empty: the file is the
	// program.
	Extract string `yaml:"extract,omitempty" json:"extract,omitempty"`
	// ChecksumSHA256 and ChecksumsSHA256 are the digests of the file of URL
	// or File, as in ReleaseConfig. They are required for a URL.
	ChecksumSHA256  string            `yaml:"checksum_sha256,omitempty" json:"checksum_sha256,omitempty"`
	ChecksumsSHA256 map[string]string `yaml:"checksums_sha256,omitempty" json:"checksums_sha256,omitempty"`
	// Auth are the credentials of the host of URL.
	Auth  *RepositoryAuth `yaml:"auth,omitempty" json:"auth,omitempty"`
	Roles []string        `yaml:"roles,omitempty" json:"roles,omitempty"` // "master", "client"; empty = all nodes
	Hosts []string        `yaml:"hosts,omitempty" json:"hosts,omitempty"` // host or hostname; empty = all nodes of the roles
}

// LabelledBlock marks programs "name" { ... } in HCL.
func (ProgramConfig) LabelledBlock() {}

// Location is the URL or the local file of the program for a platform.
func (c *ProgramConfig) Location(goos, arch string, musl bool) string {
	location := c.URL
	if location == "" {
		location = c.File
	}
	return ExpandPlatform(location, goos, arch, musl)
}

// hasMusl reports whether Alpine nodes get a file of their own.
func (c *ProgramConfig) hasMusl() bool { return strings.Contains(c.URL+c.File, "{musl}") }

// Platform is the key of checksums_sha256 for the file that a node gets:
// linux_amd64_musl for an Alpine node only when Location has {musl}.
func (c *ProgramConfig) Platform(goos, arch string, musl bool) string {
	platform := goos + "_" + arch
	if musl && goos == "linux" && c.hasMusl() {
		platform += "_musl"
	}
	return platform
}

// Digest is the digest that the plan gives for the file of a platform (a key
// of Platform); "" for a local file without one. A missing one is an error
// when the program is downloaded, and when the other platforms have one.
func (c *ProgramConfig) Digest(platform string) (string, error) {
	if c.ChecksumSHA256 != "" {
		return strings.ToLower(c.ChecksumSHA256), nil
	}
	sum := strings.ToLower(c.ChecksumsSHA256[platform])
	switch {
	case sum != "":
		return sum, nil
	case len(c.ChecksumsSHA256) > 0:
		return "", fmt.Errorf("checksums_sha256 has no digest for %s", platform)
	case c.URL != "":
		return "", fmt.Errorf("a program with a url needs checksum_sha256 or checksums_sha256 (%s)", platform)
	}
	return "", nil
}

func (c *ProgramConfig) what() string { return "programs[" + c.Name + "]" }

// ExpandPlatform replaces {os}, {arch} and {musl} in a URL or a path of the
// plan. {musl} is _musl for the musl build (Alpine) and empty otherwise, as
// in the names of the release archives.
func ExpandPlatform(s, goos, arch string, musl bool) string {
	suffix := ""
	if musl {
		suffix = "_musl"
	}
	return strings.NewReplacer("{os}", goos, "{arch}", arch, "{musl}", suffix).Replace(s)
}

// IsArchive reports whether a file is an archive that one file is taken out
// of, by its name.
func IsArchive(name string) bool {
	return strings.HasSuffix(name, ".tar.gz") || strings.HasSuffix(name, ".tgz") || strings.HasSuffix(name, ".zip")
}

// ProgramsOf are the programs of a node, by their names.
func (p *DeploymentPlan) ProgramsOf(n *NodeConfig, isMaster bool) []*ProgramConfig {
	var res []*ProgramConfig
	for i := range p.Programs {
		if c := &p.Programs[i]; AppliesTo(c.Roles, c.Hosts, n, isMaster) {
			res = append(res, c)
		}
	}
	slices.SortFunc(res, func(a, b *ProgramConfig) int { return strings.Compare(a.Name, b.Name) })
	return res
}

// PathsOf are the paths of a node: those of its platform with its
// path_overrides.
func (p *DeploymentPlan) PathsOf(n *NodeConfig) PathConfig {
	base := p.Paths.Linux
	if strings.EqualFold(n.Platform, "windows") {
		base = p.Paths.Windows
	}
	var res PathConfig
	if base != nil {
		res = *base
	}
	if o := n.PathOverrides; o != nil {
		for _, f := range []struct {
			field *string
			value string
		}{
			{&res.BinDir, o.BinDir}, {&res.ConfigDir, o.ConfigDir}, {&res.DataDir, o.DataDir}, {&res.LogDir, o.LogDir},
			{&res.TLSDir, o.TLSDir}, {&res.CNIBinDir, o.CNIBinDir}, {&res.CNIConfigDir, o.CNIConfigDir},
			{&res.AppsDir, o.AppsDir}, {&res.ProgramsDir, o.ProgramsDir},
		} {
			if f.value != "" {
				*f.field = f.value
			}
		}
	}
	return res
}

// DirsBesidePrograms are the directories of a node that programs_dir must
// stay away from: the others of paths, and the host volumes that jobs write.
func (p *DeploymentPlan) DirsBesidePrograms(n *NodeConfig) []string {
	c := p.PathsOf(n)
	dirs := []string{c.BinDir, c.ConfigDir, c.DataDir, c.LogDir, c.TLSDir, c.CNIBinDir, c.CNIConfigDir, c.AppsDir}
	if n.ClientSettings != nil {
		for _, v := range n.ClientSettings.CustomHostVolumes {
			if !v.ReadOnly {
				dirs = append(dirs, v.Path)
			}
		}
	}
	return slices.DeleteFunc(dirs, func(d string) bool { return d == "" })
}

// The directories of the system, where no program goes.
var (
	linuxSystemDirs = []string{"/bin", "/sbin", "/usr", "/etc", "/boot", "/dev", "/proc", "/sys", "/run", "/var", "/root", "/home", "/tmp",
		"/lib", "/lib32", "/lib64", "/libx32", "/libo32", "/libexec"}
	windowsSystemDirs = []string{`C:\Windows`, `C:\Program Files`, `C:\Program Files (x86)`, `C:\ProgramData`, `C:\Users`}
)

// SystemDirs are the directories of the system of a node.
func SystemDirs(windows bool) []string {
	if windows {
		return slices.Clone(windowsSystemDirs)
	}
	return slices.Clone(linuxSystemDirs)
}

// RefusedProgramsDir says why programs cannot go into dir, by its text: it is
// not absolute, or it is, contains or is inside a directory of the system or
// one of others. The driver calls it again with the path that has no links.
func RefusedProgramsDir(dir string, windows bool, others []string) error {
	parts, err := pathParts(dir, windows)
	if err != nil {
		return fmt.Errorf("%q %w", dir, err)
	}
	// The directory gets rights of its own, which reach everything in it. So
	// it can be no root, also not that of a drive without a system.
	if windows && len(parts) == 1 {
		return fmt.Errorf("%q is the root of a drive: give a directory on it", dir)
	}
	for _, list := range []struct {
		dirs []string
		what string
	}{
		{SystemDirs(windows), "a directory of the system"},
		{others, "a directory of the node with another use"},
	} {
		for _, d := range list.dirs {
			other, err := pathParts(d, windows)
			if err != nil {
				continue // it is no place on the node that a path leads to
			}
			rel := relation(parts, other)
			if rel == "" {
				continue
			}
			return fmt.Errorf("%q %s %s, %s", dir, rel, d, list.what)
		}
	}
	return nil
}

// How a directory is related to another one.
const (
	relIs       = "is"
	relInside   = "is inside"
	relContains = "contains"
)

// relation is how a directory is related to another one, by the names of
// their paths, or empty when neither is in the other.
func relation(parts, other []string) string {
	n := min(len(parts), len(other))
	switch {
	case !slices.Equal(parts[:n], other[:n]):
		return ""
	case len(parts) > len(other):
		return relInside
	case len(parts) < len(other):
		return relContains
	}
	return relIs
}

// AbsoluteDir reports whether a path of the plan names a directory of the node
// without doubt: it is absolute and has no "..".
func AbsoluteDir(dir string, windows bool) bool {
	_, err := pathParts(dir, windows)
	return err == nil
}

// windowsNameRe finds what makes a name of Windows another spelling of a
// second one: a short name (PROGRA~1), or a dot or a space at the end.
var windowsNameRe = regexp.MustCompile(`~[0-9]|[. ]$`)

// pathParts are the names of an absolute path, of Windows in small letters
// and with the drive first.
func pathParts(p string, windows bool) ([]string, error) {
	if p == "" {
		return nil, errors.New("is empty")
	}
	if strings.ContainsFunc(p, unicode.IsControl) {
		return nil, errors.New("has a control character")
	}
	var parts []string
	if windows {
		if !windowsAbsRe.MatchString(p) {
			return nil, errors.New(`is no absolute path with a drive (like C:\norca-programs)`)
		}
		p = strings.ToLower(strings.ReplaceAll(p, `\`, "/"))
		if strings.ContainsAny(p[2:], `:*?"<>|`) {
			return nil, errors.New("has a character that Windows does not allow in names")
		}
		parts = []string{p[:2]}
		p = p[2:]
	} else if !strings.HasPrefix(p, "/") {
		return nil, errors.New("is no absolute path")
	}
	for name := range strings.SplitSeq(p, "/") {
		switch {
		case name == "" || name == ".":
		case name == "..":
			return nil, errors.New("has a ..")
		case windows && windowsNameRe.MatchString(name):
			return nil, fmt.Errorf("has the name %q, which Windows takes for another one", name)
		default:
			parts = append(parts, name)
		}
	}
	return parts, nil
}

var (
	// programNameRe is the name of a file on Linux and Windows. It does not
	// begin with a dot: the deployer uploads under such names.
	programNameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,62}$`)
	placeholderRe = regexp.MustCompile(`\{[^{}]*\}?|\}`)
)

// ValidProgramName reports whether a program can have the name.
func ValidProgramName(name string) bool { return programNameRe.MatchString(name) }

// programNode is a node that gets a program.
type programNode struct {
	*NodeConfig
	name string // in an error
}

// programNodes are the nodes that a filter of roles and hosts selects.
func (p *DeploymentPlan) programNodes(roles, hosts []string) []programNode {
	var res []programNode
	add := func(role string, nodes []NodeConfig) {
		for i := range nodes {
			if n := &nodes[i]; AppliesTo(roles, hosts, n, role == RoleMaster) {
				res = append(res, programNode{n, nodeName(role, i, n)})
			}
		}
	}
	add(RoleMaster, p.Inventory.Masters)
	add(RoleClient, p.Inventory.Clients)
	return res
}

func (p *DeploymentPlan) validatePrograms() error {
	names := map[string]bool{}
	for i := range p.Programs {
		c := &p.Programs[i]
		what := fmt.Sprintf("programs[%d]", i)
		if !ValidProgramName(c.Name) {
			return fmt.Errorf("%s: name %q must be letters, digits, '_', '.' or '-' (not '.' or '-' first)", what, c.Name)
		}
		// Windows does not tell small letters from capitals.
		key := strings.ToLower(c.Name)
		if names[key] {
			return fmt.Errorf("%s: the name %q is given twice (small letters and capitals count as the same)", what, c.Name)
		}
		names[key] = true
		if err := validateRoles(c.what(), c.Roles); err != nil {
			return err
		}
		if err := p.validateHosts(c.what(), c.Hosts); err != nil {
			return err
		}
		if err := c.validateSource(); err != nil {
			return err
		}
		nodes := p.programNodes(c.Roles, c.Hosts)
		if err := p.validateProgramFiles(c, nodes); err != nil {
			return err
		}
		for _, n := range nodes {
			if n.Platform == "windows" && windowsDeviceRe.MatchString(c.Name) {
				return fmt.Errorf("%s: %s is a Windows node, where %q is the name of a device", c.what(), n.name, c.Name)
			}
			if err := RefusedProgramsDir(p.PathsOf(n.NodeConfig).ProgramsDir, n.Platform == "windows", p.DirsBesidePrograms(n.NodeConfig)); err != nil {
				return fmt.Errorf("%s: programs_dir %w. Set paths.%s.programs_dir or path_overrides.programs_dir to a directory of its own",
					n.name, err, n.Platform)
			}
		}
	}
	for i := range p.Scripts {
		for _, name := range p.Scripts[i].Programs {
			if !slices.ContainsFunc(p.Programs, func(c ProgramConfig) bool { return c.Name == name }) {
				return fmt.Errorf("scripts[%d] (%s): programs: %s is no program of the plan", i, p.Scripts[i].Name, shownName(name))
			}
		}
	}
	return nil
}

// validateSource checks the keys that say where the program comes from.
func (c *ProgramConfig) validateSource() error {
	what := c.what()
	if (c.URL == "") == (c.File == "") {
		return fmt.Errorf("%s: exactly one of url or file is required", what)
	}
	location := c.Location("linux", "amd64", false)
	if ph := placeholderRe.FindString(location); ph != "" {
		ph = strconv.Quote(ph)
		if c.URL != "" && !plainURLRe.MatchString(c.URL) {
			ph = "a part of url in braces" // it can be one of a password
		}

		return fmt.Errorf("%s: %s is no placeholder (there are {os}, {arch} and {musl})", what, ph)
	}
	file := location
	if c.URL != "" {
		// The URL is in no error: it may have a password.
		u, err := url.Parse(location)
		switch {
		case err != nil || u.Scheme != "https" || u.Host == "":
			return fmt.Errorf("%s: url must be an https URL with a host", what)
		case u.User != nil:
			return fmt.Errorf("%s: url has credentials; they go into auth, where the password can be encrypted", what)
		case strings.ContainsFunc(c.URL, unicode.IsSpace):
			return fmt.Errorf("%s: url must not contain whitespace", what)
		}
		file = u.Path
	}
	if c.Extract != "" {
		if !fs.ValidPath(c.Extract) || c.Extract == "." || strings.Contains(c.Extract, `\`) || strings.ContainsFunc(c.Extract, unicode.IsControl) {
			return fmt.Errorf("%s: extract %q must be the name of a file in the archive, or the end of its path (bin/tool)", what, c.Extract)
		}
		if !IsArchive(file) {
			return fmt.Errorf("%s: extract needs an archive (.tar.gz, .tgz or .zip), not %q", what, path.Base(file))
		}
	}
	if a := c.Auth; a != nil {
		switch {
		case c.URL == "":
			return fmt.Errorf("%s: auth is for a url", what)
		case a.Username == "" || a.Password == "":
			return fmt.Errorf("%s: auth needs username and password", what)
		case strings.ContainsAny(a.Username, ": \t\r\n"):
			return fmt.Errorf("%s: auth.username must have no colon and no whitespace", what)
		}
	}
	if err := validateChecksums(what, c.ChecksumSHA256, c.ChecksumsSHA256, releasePlatformRe, "linux_amd64, linux_arm64_musl, windows_amd64"); err != nil {
		return err
	}
	for _, k := range slices.Sorted(maps.Keys(c.ChecksumsSHA256)) {
		if strings.HasSuffix(k, "_musl") && !c.hasMusl() {
			return fmt.Errorf("%s.checksums_sha256.%s is not used: without {musl} in url or file an Alpine node gets the file of the other Linux nodes", what, k)
		}
	}
	return nil
}

// validateProgramFiles checks the digests and the local files for the
// platforms of the nodes. Whether a Linux node is Alpine is known only after
// the connection. So with {musl} one of the two files is enough here, and
// apply reports the one that a node lacks before it changes any node.
func (p *DeploymentPlan) validateProgramFiles(c *ProgramConfig, nodes []programNode) error {
	files := map[string]bool{}
	for _, n := range nodes {
		builds := []bool{false}
		if n.Platform == "linux" && c.hasMusl() {
			builds = []bool{false, true}
		}
		files[c.Location(n.Platform, n.Arch, false)] = true

		var err error
		for _, musl := range builds {
			var errBuild error
			if _, errBuild = c.Digest(c.Platform(n.Platform, n.Arch, musl)); errBuild == nil && c.File != "" {
				errBuild = p.checkProgramFile(c.Location(n.Platform, n.Arch, musl))
			}
			if errBuild == nil {
				err = nil
				break
			}
			if err == nil {
				err = errBuild
			}
		}
		if err != nil {
			return fmt.Errorf("%s: %w", c.what(), err)
		}
	}
	if c.ChecksumSHA256 != "" && len(files) > 1 {
		return fmt.Errorf("%s.checksum_sha256 is the digest of one file, but the nodes need %d: give checksums_sha256 with the digest of each", c.what(), len(files))
	}
	return nil
}

// checkProgramFile tests the file of a program on the deployer machine. A
// directory is mostly an unpacked archive.
func (p *DeploymentPlan) checkProgramFile(file string) error {
	info, err := os.Stat(p.ResolveLocalPath(file))
	switch {
	case err != nil:
		return err
	case info.IsDir():
		return fmt.Errorf("%s is a directory: name the file in it", file)
	case !info.Mode().IsRegular():
		return fmt.Errorf("%s is no regular file", file)
	}
	return nil
}

// programsWarning names the programs that a machine of node scaling lacks.
func (p *DeploymentPlan) programsWarning() string {
	if p.NodeScaling == nil || !p.NodeScaling.Enabled {
		return ""
	}
	var names []string
	for _, c := range p.ProgramsOf(&NodeConfig{}, false) {
		names = append(names, c.Name)
	}
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("programs: the machines that node scaling creates do not get %s: no deployer visits them. "+
		"Put the programs into the image of the machines", strings.Join(names, ", "))
}
