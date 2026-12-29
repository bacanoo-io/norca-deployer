// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package packages installs the host packages of a node with the package
// manager of the node: apt (Debian, Ubuntu), dnf (RHEL, Rocky Linux,
// AlmaLinux), apk (Alpine); none on a system without one.
// A driver returns steps (internal/platform/step), so that the SSH path and
// the install script of a scaled machine do the same.
package packages

import (
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/artifacts"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const (
	SourcesDir     = "/etc/apt/sources.list.d"
	KeyringsDir    = "/etc/apt/keyrings"
	PreferencesDir = "/etc/apt/preferences.d"
	AuthDir        = "/etc/apt/auth.conf.d"
	// DebDir holds the .deb files copied by the deployer.
	DebDir = "/var/lib/norca-deployer/debs"
	// AptIndexDir holds, per repository, the digest of its files whose
	// indexes apt-get update read last (without update_cache).
	AptIndexDir = "/var/lib/norca-deployer/apt-index"
	// DnfIndexDir holds, per repository, the digest of its files whose
	// metadata dnf makecache read last; ApkIndexDir that of the
	// repositories file and keys whose indexes apk update read last.
	DnfIndexDir = "/var/lib/norca-deployer/dnf-index"
	ApkIndexDir = "/var/lib/norca-deployer/apk-index"

	// DefaultLockTimeout is the dpkg lock wait in seconds without host_packages.lock_timeout.
	DefaultLockTimeout = 300
)

// Manager is the driver of a package manager.
type Manager interface {
	// Name is the package manager: apt, dnf, apk, none.
	Name() string
	// Arch maps a GOARCH name to the {arch} of a package file of this
	// manager.
	Arch(goarch string) string
	// Steps installs a selection: the repositories (key, source, pin,
	// credentials), the cache refresh, the packages, the holds and the
	// check of the installed versions.
	Steps(sel *Selection, c Context) ([]step.Step, error)
}

// Resolver decrypts inline secrets.
type Resolver func(string) (string, error)

// Context is what the steps of a selection depend on.
type Context struct {
	Plan *config.DeploymentPlan
	// Arch is the GOARCH of the node, for the {arch} of package files.
	Arch    string
	Resolve Resolver
	// Script makes the steps of the install script of a scaled machine: a
	// package of a local file cannot be copied there and is only checked.
	Script bool
	// Candidates are packages of the selection that must have a candidate
	// in the repositories of the node: the install step checks them after
	// the index update and fails before the install when one has none. A
	// package the selection gives as a local file needs none.
	Candidates []Candidate
	// Added are packages of the selection that the libvirt block added and
	// host_packages does not name. Their hold is the operator's: they are
	// installed, but never held, released or pinned, and one held by hand
	// is left at its version.
	Added []string
	// Optional are packages of Added that are installed only when the
	// repositories of the node have them (apt): a package a release of a
	// derivative may lack. They need no candidate, and a missing one is no
	// error.
	Optional []string
}

// Candidate is a package that must have a candidate, and the repository it
// comes from, for the error.
type Candidate struct {
	Name, Repository string
}

// candidateHints say how a repository of the libvirt packages is enabled.
var candidateHints = map[string]string{
	"universe":  "(add-apt-repository universe)",
	"CRB":       "(set libvirt.enable_crb or dnf config-manager --set-enabled crb)",
	"community": "(uncomment the community line of /etc/apk/repositories)",
}

// candidateMessage is the error of a package without a candidate.
func candidateMessage(c Candidate) string {
	msg := "package " + c.Name + " has no candidate"
	if c.Repository == "" {
		// host_packages names it and may take it from its own repository.
		return msg + ": check the repositories of the node and of host_packages"
	}
	msg += ": enable the " + c.Repository + " repository"
	if hint := candidateHints[c.Repository]; hint != "" {
		msg += " " + hint
	}
	return msg
}

// checkedCandidates returns the candidates of the packages of the selection
// that come from the repositories, in the order of the selection: a local
// file needs no candidate.
func checkedCandidates(sel *Selection, cands []Candidate) []Candidate {
	var out []Candidate
	for _, p := range sel.Packages {
		if p.File != "" {
			continue
		}
		if i := slices.IndexFunc(cands, func(c Candidate) bool { return c.Name == p.Name }); i >= 0 {
			out = append(out, cands[i])
		}
	}
	return out
}

// aptCandidateCheck stops unless every package has a candidate: apt-cache
// policy prints "Candidate: (none)" for a known package without one, and
// nothing for an unknown package. An installed package of added is never
// installed again, so it needs none (its repository may be gone since).
func aptCandidateCheck(cands []Candidate, added []string) string {
	q := connector.ShellQuote
	var b strings.Builder
	for _, c := range cands {
		check := fmt.Sprintf("apt_c=$(LC_ALL=C apt-cache policy %s 2>/dev/null | awk '$1 == \"Candidate:\" { print $2; exit }')\n", q(c.Name)) +
			fmt.Sprintf("case $apt_c in '' | '(none)') die %s ;; esac\n", q(candidateMessage(c)))
		if slices.Contains(added, c.Name) {
			check = "if ! apt_has " + q(c.Name) + " ''; then\n" + check + "fi\n"
		}
		b.WriteString(check)
	}
	return b.String()
}

// aptAdded sets apt_added to the packages of the libvirt block (Added) the
// install names: those that are missing. An installed one, held or not,
// stays at its version: the VM hosts get no unplanned upgrade of qemu or
// libvirt, and the versions of the migration peers do not drift. The
// names are those of the table, without shell characters.
func aptAdded(names, optional []string) string {
	var required, maybe []string
	for _, n := range names {
		if slices.Contains(optional, n) {
			maybe = append(maybe, connector.ShellQuote(n))
		} else {
			required = append(required, connector.ShellQuote(n))
		}
	}
	out := "apt_added=\n"
	if len(required) > 0 {
		out += "for apt_p in " + strings.Join(required, " ") + "; do\n" +
			"  if ! apt_has \"$apt_p\" ''; then\n" +
			"    apt_added=\"$apt_added $apt_p\"\n  fi\ndone\n"
	}
	if len(maybe) > 0 {
		// An optional package only when apt has it.
		out += "for apt_p in " + strings.Join(maybe, " ") + "; do\n" +
			"  if ! apt_has \"$apt_p\" '' && apt_candidate \"$apt_p\"; then\n" +
			"    apt_added=\"$apt_added $apt_p\"\n  fi\ndone\n"
	}
	return out + "# shellcheck disable=SC2086 # one word per package\n"
}

// aptMarkManualStep marks the packages of the libvirt block (Added) that
// are installed only as a dependency of another package as installed by
// hand (decided 2026-12-06): the removal of that package or apt-get
// autoremove leaves them. apt-mark changes no version. It reports a change
// only when it marks one.
func aptMarkManualStep(names []string) step.Step {
	list := "$(apt-mark showauto " + quoteNames(names)
	s := decide(step.Step{Name: "apt packages marked manual", Lines: true},
		"for apt_p in "+list+"); do\n"+
			write+"  apt-mark manual \"$apt_p\"\n"+
			"  log \"package $apt_p marked as installed by hand (it came as a dependency)\"\n"+
			"  echo \"changed $apt_p\"\ndone")
	s.Preview = strings.Replace(s.Preview, list, list+" "+aptNoCache, 1)
	return s
}

// quoteNames returns names shell-quoted and joined by spaces.
func quoteNames(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = connector.ShellQuote(n)
	}
	return strings.Join(quoted, " ")
}

// SourcePath is the deb822 source file of a repository.
func SourcePath(repo *config.AptRepository) string {
	return fmt.Sprintf("%s/norca-%s.sources", SourcesDir, repo.Name)
}

// KeyringPath is the keyring of a repository, referenced by Signed-By. APT
// reads armored keys from .asc files and binary keys from .gpg files.
func KeyringPath(repo *config.AptRepository, armored bool) string {
	ext := ".gpg"
	if armored {
		ext = ".asc"
	}
	return fmt.Sprintf("%s/norca-%s%s", KeyringsDir, repo.Name, ext)
}

// PreferencesPath is the APT pin of a repository.
func PreferencesPath(repo *config.AptRepository) string {
	return fmt.Sprintf("%s/norca-%s.pref", PreferencesDir, repo.Name)
}

// AuthPath is the credentials file of a repository.
func AuthPath(repo *config.AptRepository) string {
	return fmt.Sprintf("%s/norca-%s.conf", AuthDir, repo.Name)
}

// RenderSource renders the deb822 source of a repository.
func RenderSource(repo *config.AptRepository, keyring string) string {
	var sb strings.Builder
	sb.WriteString("# Managed by norca-deployer. Do not edit.\n")
	sb.WriteString("Types: deb\n")
	sb.WriteString(fmt.Sprintf("URIs: %s\n", repo.URI))
	sb.WriteString(fmt.Sprintf("Suites: %s\n", repo.Suite))
	if len(repo.Components) > 0 {
		sb.WriteString(fmt.Sprintf("Components: %s\n", strings.Join(repo.Components, " ")))
	}
	if len(repo.Architectures) > 0 {
		sb.WriteString(fmt.Sprintf("Architectures: %s\n", strings.Join(repo.Architectures, " ")))
	}
	sb.WriteString(fmt.Sprintf("Signed-By: %s\n", keyring))
	return sb.String()
}

// RenderPreferences pins the packages of a repository by its release fields
// (pin_release), or else by its origin host. An origin pin applies to every
// repository on the same host.
func RenderPreferences(repo *config.AptRepository) string {
	host := repo.URI
	if u, err := url.Parse(repo.URI); err == nil {
		host = u.Hostname()
	}
	pkgs := "*"
	if len(repo.PinPackages) > 0 {
		pkgs = strings.Join(repo.PinPackages, " ")
	}
	pin := fmt.Sprintf("origin %q", host)
	if repo.PinRelease != "" {
		pin = "release " + repo.PinRelease
	}
	return fmt.Sprintf("# Managed by norca-deployer. Do not edit.\nPackage: %s\nPin: %s\nPin-Priority: %d\n",
		pkgs, pin, repo.PinPriority)
}

// RenderAuth renders an apt_auth.conf entry. The machine is the URI without
// its scheme, so that the credentials only apply below it.
func RenderAuth(repo *config.AptRepository, password string) string {
	machine := repo.URI
	if u, err := url.Parse(repo.URI); err == nil {
		machine = u.Host + strings.TrimRight(u.Path, "/")
	}
	return fmt.Sprintf("# Managed by norca-deployer. Do not edit.\nmachine %s\nlogin %s\npassword %s\n",
		machine, repo.Auth.Username, password)
}

// Selection is the part of the block of one package manager that applies
// to one node: its repositories (apt, dnf or apk) and its packages.
type Selection struct {
	Repositories    []config.AptRepository
	DnfRepositories []config.DnfRepository
	ApkRepositories []config.ApkRepository
	Packages        []config.HostPackage
}

// Empty reports whether nothing is to be done on the node.
func (s *Selection) Empty() bool {
	return !s.hasRepositories() && len(s.Packages) == 0
}

func (s *Selection) hasRepositories() bool {
	return len(s.Repositories) > 0 || len(s.DnfRepositories) > 0 || len(s.ApkRepositories) > 0
}

// BlockManagers are the package managers that have a block in
// host_packages.
var BlockManagers = []string{config.PackageManagerApt, config.PackageManagerDnf, config.PackageManagerApk}

// Block returns what the block of a package manager selects for a node, and
// whether the plan has that block at all.
func Block(hp *config.HostPackages, manager string, node *config.NodeConfig, isMaster bool) (*Selection, bool) {
	if hp == nil {
		return &Selection{}, false
	}
	switch manager {
	case config.PackageManagerApt:
		return Select(hp.Apt, node, isMaster), hp.Apt != nil
	case config.PackageManagerDnf:
		return SelectDnf(hp.Dnf, node, isMaster), hp.Dnf != nil
	case config.PackageManagerApk:
		return SelectApk(hp.Apk, node, isMaster), hp.Apk != nil
	}
	return &Selection{}, false
}

// Installs reports whether the selection installs a package.
func (s *Selection) Installs(name string) bool {
	for _, p := range s.Packages {
		if p.Name == name {
			return true
		}
	}
	return false
}

// NeedsIndex reports whether the package manager has to read repository
// indexes: true when a repository is configured or a package is not a
// local file. Nodes without any reachable repository can install local
// package files only.
func (s *Selection) NeedsIndex() bool {
	if s.hasRepositories() {
		return true
	}
	for _, p := range s.Packages {
		if p.File == "" {
			return true
		}
	}
	return false
}

// Select filters the repositories and packages of the apt block by the
// node's role and host.
func Select(apt *config.AptPackages, node *config.NodeConfig, isMaster bool) *Selection {
	sel := &Selection{}
	if apt == nil {
		return sel
	}
	for _, r := range apt.Repositories {
		if config.AppliesTo(r.Roles, nil, node, isMaster) {
			sel.Repositories = append(sel.Repositories, r)
		}
	}
	for _, p := range apt.Install {
		if config.AppliesTo(p.Roles, p.Hosts, node, isMaster) {
			sel.Packages = append(sel.Packages, p)
		}
	}
	return sel
}

// InstallCommand builds the apt-get command line. targets are package specs
// (name or name=version) or absolute paths of local .deb files; they are
// validated by the configuration loader and quoted here as well. downgrades lets
// a package without a version go down to its candidate.
func InstallCommand(targets []string, lockTimeout int, downgrades bool) string {
	if lockTimeout <= 0 {
		lockTimeout = DefaultLockTimeout
	}
	args := []string{
		"DEBIAN_FRONTEND=noninteractive",
		"apt-get", "install", "-y", "-q",
		"--no-install-recommends",
		// Packages held by an earlier apply are upgraded on purpose when
		// their pinned version changes.
		"--allow-change-held-packages",
	}
	// A package with a version (name=version, or a local file) ends at that
	// version, also when the node has a newer one.
	if downgrades || slices.ContainsFunc(targets, func(t string) bool { return strings.Contains(t, "=") || strings.HasPrefix(t, "/") }) {
		args = append(args, "--allow-downgrades")
	}
	args = append(args,
		"-o", fmt.Sprintf("DPkg::Lock::Timeout=%d", lockTimeout),
		"-o", "Dpkg::Options::=--force-confdef",
		"-o", "Dpkg::Options::=--force-confold",
	)
	for _, t := range targets {
		args = append(args, connector.ShellQuote(t))
	}
	return strings.Join(args, " ")
}

// aptNoCache keeps the programs of apt from writing their cache, for a command
// that must only read: an empty name turns a cache off (apt.conf). It comes
// after the arguments, so that nothing can be taken for its value.
const aptNoCache = "-o Dir::Cache::pkgcache= -o Dir::Cache::srcpkgcache="

// aptFunctions are the shell functions of the apt steps.
const aptFunctions = `# installed_version NAME prints the version of an installed Debian package.
installed_version() {
  # shellcheck disable=SC2016 # dpkg-query fields, not shell variables
  dpkg-query -W -f='${Status} ${Version}\n' "$1" 2>/dev/null | awk '$3 == "installed" { print $4 }'
}

# apt_has NAME VERSION is true when the package is installed (at VERSION,
# when one is given).
apt_has() {
  apt_v=$(installed_version "$1")
  [ -n "$apt_v" ] && { [ -z "$2" ] || [ "$apt_v" = "$2" ]; }
}

# apt_candidate NAME is true when apt has a candidate for the package.
apt_candidate() {
  apt_c=$(LC_ALL=C apt-cache policy "$1" 2>/dev/null | awk '$1 == "Candidate:" { print $2; exit }')
  case $apt_c in '' | '(none)') return 1 ;; esac
}

# deb_field FILE FIELD prints a field of a .deb file.
deb_field() {
  dpkg-deb -f "$1" "$2" 2>/dev/null
}

# deb_check FILE NAME VERSION stops unless a .deb holds the package NAME
# (at VERSION, when one is given).
deb_check() {
  deb_name=$(deb_field "$1" Package) || die "package $2: ${1##*/} is not a valid .deb"
  deb_version=$(deb_field "$1" Version)
  [ "$deb_name" = "$2" ] || die "package $2: ${1##*/} contains package $deb_name"
  [ -z "$3" ] || [ "$deb_version" = "$3" ] || die "package $2: ${1##*/} has version $deb_version, expected $3"
}

# expect_package NAME VERSION stops unless the package is installed (at
# VERSION, when one is given).
expect_package() {
  apt_v=$(installed_version "$1")
  [ -n "$apt_v" ] || die "package $1 is not installed after apt-get install"
  [ -z "$2" ] || [ "$apt_v" = "$2" ] || die "package $1: version $apt_v installed, $2 requested"
  log "package $1 $apt_v"
}

# require_package NAME VERSION FILE stops unless a package that the plan
# installs from a local .deb file is installed: the install script of a
# machine cannot reach a file on the deployer machine.
require_package() {
  apt_has "$1" "$2" || die "package $1${2:+ $2} is installed from the local file $3 on the deployer machine: install it into the image first"
}

# is_held NAME reports whether apt holds a package.
is_held() {
  apt-mark showhold | grep -qxF -- "$1"
}

# apt_offers NAME is apt_candidate for a plan: apt-cache writes no cache.
apt_offers() {
  apt_c=$(LC_ALL=C apt-cache policy "$1" ` + aptNoCache + ` 2>/dev/null | awk '$1 == "Candidate:" && !n++ { print $2 }')
  case $apt_c in '' | '(none)') return 1 ;; esac
}

# apt_plan_held NAME is is_held for a plan: apt-mark writes no cache.
apt_plan_held() {
  apt-mark showhold ` + aptNoCache + ` | grep -xF -- "$1" >/dev/null
}

# apt_unread is true when the node has no index of a repository.
apt_unread() {
  for apt_f in /var/lib/apt/lists/*_Packages*; do
    if [ -e "$apt_f" ]; then return 1; fi
  done
}

# apt_current NAME is true when the package is installed at its candidate, or
# has none: what an install without a version ends at. The candidate is not
# known when a repository changes before.
apt_current() {
  apt_v=$(installed_version "$1")
  [ -n "$apt_v" ] && [ -z "$plan_after" ] || return 1
  ! apt_offers "$1" || [ "$apt_v" = "$apt_c" ]
}

# apt_plan NAME VERSION says in a plan what the install does with a package
# that is not as it must be.
apt_plan() {
  apt_to=$2
  if [ -z "$apt_to" ] && [ -z "$plan_after" ] && apt_offers "$1"; then apt_to=$apt_c; fi
  plan_package "$1" "$(installed_version "$1")" "$apt_to"
}

# apt_along NAME is apt_plan for a package without a version, where nothing is
# installed while no package of the plan is missing. An install names all of
# them, so it takes also an installed one to its candidate. plan_install says
# whether there is one: it is '' for no, yes, or what the run does before that is
# known.
apt_along() {
  if apt_has "$1" ''; then
    if [ -z "$plan_install" ] || apt_current "$1"; then return 0; fi
    if [ "$plan_install" != yes ] && [ -z "$plan_after" ]; then
      plan_open "package $1 $(installed_version "$1") may change, version known after $plan_install" "$plan_install"
      return 0
    fi
  fi
  apt_plan "$1" ''
}

# apt_plan_optional NAME is apt_plan for a missing package that is installed
# only when a repository has it.
apt_plan_optional() {
  if apt_offers "$1"; then
    apt_plan "$1" ''
  elif [ -n "$plan_after" ]; then
    plan_open "package $1 is installed if the repositories have it" "$plan_after"
  fi
}
` + planFunctions

// Apt is the driver of apt.
type Apt struct{}

var _ Manager = Apt{}

// Name implements Manager.
func (Apt) Name() string { return config.PackageManagerApt }

// Arch implements Manager: the Debian names.
func (Apt) Arch(goarch string) string { return config.DebArch(goarch) }

// Steps implements Manager. The steps are: apt is there; per repository its
// files (keyring, source, pin, credentials; the files of a setting the plan
// dropped are removed); the local .deb files (copied and checked over SSH,
// required to be installed in the install script); apt-get update and
// install (every time while update_cache is on, so that a package without a
// version follows its candidate; else only when a package is missing or not
// at its version); the holds; the check of the installed versions.
func (Apt) Steps(sel *Selection, c Context) ([]step.Step, error) {
	if sel.Empty() {
		// The files of repositories an earlier plan gave the node; a new
		// machine has none.
		if c.Script {
			return nil, nil
		}
		return []step.Step{aptDroppedRepositoriesStep(nil)}, nil
	}
	hp := c.Plan.HostPackages
	if hp == nil {
		// A plan without host_packages: the packages of the libvirt block.
		hp = &config.HostPackages{}
	}
	steps := []step.Step{decide(step.Step{Name: "apt"},
		"if ! command -v apt-get >/dev/null 2>&1 || ! command -v dpkg-query >/dev/null 2>&1; then\n"+
			"  die \"host_packages need a Debian-based node with apt-get and dpkg\"\nfi")}
	lockTimeout := hp.LockTimeout
	if lockTimeout <= 0 {
		lockTimeout = DefaultLockTimeout
	}
	q := connector.ShellQuote
	updates := hp.UpdateCache == nil || *hp.UpdateCache
	repos := make([]repositoryCheck, 0, len(sel.Repositories))
	// unread are the conditions that the node has read the indexes; without
	// them the preview knows no version.
	const read = " || plan_after='the indexes are read'\n"
	unread := ""
	if updates {
		unread = "! apt_unread" + read
	}
	for i := range sel.Repositories {
		s, err := repositoryStep(c, &sel.Repositories[i])
		if err != nil {
			return nil, err
		}
		repos = append(repos, aptRepositoryCheck(&sel.Repositories[i], s.Files))
		if !updates {
			// Without update_cache nothing else reads the index of a new
			// or changed repository: read it when its files changed, and
			// again until an update has read these files (a stamp of their
			// digest, written after the update), so that a failed update
			// is not forgotten once the files are in place.
			stampIndexes(&s, AptIndexDir, sel.Repositories[i].Name, fmt.Sprintf("apt-get update -q -o DPkg::Lock::Timeout=%d", lockTimeout),
				"repository "+sel.Repositories[i].Name+": indexes read")
			unread += s.Check + read
		}
		steps = append(steps, s)
	}
	steps = append(steps, aptDroppedRepositoriesStep(sel.Repositories))
	if len(sel.Packages) == 0 {
		return steps, nil
	}

	kept := make([]string, 0, 2*len(sel.Repositories))
	for i := range sel.Repositories {
		kept = append(kept, path.Base(SourcePath(&sel.Repositories[i])), path.Base(PreferencesPath(&sel.Repositories[i])))
	}
	after := planAfter(unread+planDropped([]string{SourcesDir + "/norca-*.sources", PreferencesDir + "/norca-*.pref"}, kept), repos)
	// plan are the lines of the preview, one per package: a condition, which
	// is that of the check where it can be, and what is said without it.
	// installs are the lines that set plan_install of apt_along.
	var targets, has, expect, heldOnce, added, plan, installs []string
	for i := range sel.Packages {
		p := &sel.Packages[i]
		if slices.Contains(c.Added, p.Name) {
			// Installed only when missing: chosen at run time (aptAdded).
			added = append(added, p.Name)
			if slices.Contains(c.Optional, p.Name) {
				// Only when apt has it.
				has = append(has, "{ apt_has "+q(p.Name)+" '' || ! apt_candidate "+q(p.Name)+"; }")
				plan = append(plan, "apt_has "+q(p.Name)+" '' || apt_plan_optional "+q(p.Name))
				installs = append(installs, "apt_has "+q(p.Name)+" '' || { [ -z \"$plan_after\" ] && ! apt_offers "+q(p.Name)+"; } || plan_install=yes")
				expect = append(expect, "if apt_has "+q(p.Name)+" '' || apt_candidate "+q(p.Name)+"; then expect_package "+q(p.Name)+" ''; fi")
				continue
			}
			has = append(has, "apt_has "+q(p.Name)+" ''")
			plan = append(plan, has[len(has)-1]+" || apt_plan "+q(p.Name)+" ''")
			installs = append(installs, has[len(has)-1]+" || plan_install=yes")
			expect = append(expect, "expect_package "+q(p.Name)+" ''")
			continue
		}
		if p.File == "" && p.Hold && p.Version == "" {
			// Installed once, by its own step: an install of the name on
			// every apply would move it to the candidate past the hold.
			heldOnce = append(heldOnce, p.Name)
			expect = append(expect, "expect_package "+q(p.Name)+" ''")
			continue
		}
		if p.File == "" {
			spec := p.Name
			if p.Version != "" {
				spec += "=" + p.Version
			}
			targets = append(targets, spec)
			has = append(has, "apt_has "+q(p.Name)+" "+q(p.Version))
			installs = append(installs, has[len(has)-1]+" || plan_install=yes")
			switch {
			case p.Version != "":
				plan = append(plan, has[len(has)-1]+" || apt_plan "+q(p.Name)+" "+q(p.Version))
			case updates:
				// The install of every apply follows the candidate.
				plan = append(plan, "apt_current "+q(p.Name)+" || apt_plan "+q(p.Name)+" ''")
			default:
				plan = append(plan, "apt_along "+q(p.Name))
			}
			expect = append(expect, "expect_package "+q(p.Name)+" "+q(p.Version))
			continue
		}
		local := c.Plan.DebFile(p, c.Arch)
		if c.Script {
			// The machine cannot reach the file: it must be in the image.
			steps = append(steps, step.Step{
				Name: "apt package " + p.Name, Functions: aptFunctions, EveryTime: true,
				Apply: "require_package " + q(p.Name) + " " + q(p.Version) + " " + q(filepath.Base(local)),
			})
			expect = append(expect, "expect_package "+q(p.Name)+" "+q(p.Version))
			continue
		}
		sum, err := artifacts.FileSHA256(local)
		if err != nil {
			return nil, fmt.Errorf("package %q: %w", p.Name, err)
		}
		if p.SHA256 != "" && !strings.EqualFold(sum, p.SHA256) {
			return nil, fmt.Errorf("package %q: %s has sha256 %s, expected %s", p.Name, local, sum, p.SHA256)
		}
		remote := path.Join(DebDir, filepath.Base(local))
		steps = append(steps, step.Step{
			Name:      "apt package file " + filepath.Base(local),
			Dirs:      []step.Dir{{Path: DebDir, Mode: 0o755}},
			Files:     []step.File{{Path: remote, Mode: 0o644, Local: local, SHA256: sum}},
			Functions: aptFunctions,
			Apply:     "deb_check " + q(remote) + " " + q(p.Name) + " " + q(p.Version),
			EveryTime: true,
		})
		targets = append(targets, remote)
		// The version of the file is the one to find installed.
		has = append(has, "apt_has "+q(p.Name)+` "$(deb_field `+q(remote)+` Version)"`)
		plan = append(plan, planFile("apt_has", "apt_plan", p, remote, sum, has[len(has)-1]))
		installs = append(installs, planFileInstall("apt_has", p, remote, sum, has[len(has)-1]))
		expect = append(expect, "expect_package "+q(p.Name)+` "$(deb_field `+q(remote)+` Version)"`)
	}

	update := ""
	if sel.NeedsIndex() && updates {
		update = fmt.Sprintf("apt-get update -q -o DPkg::Lock::Timeout=%d\n", lockTimeout)
	}
	// Every candidate is checked before the first install, so that none of
	// them is installed when one is missing.
	cands := checkedCandidates(sel, c.Candidates)
	// Only a pin above 1000 makes a lower version the candidate of an installed
	// package.
	down := slices.ContainsFunc(sel.Repositories, func(r config.AptRepository) bool { return r.PinPriority > 1000 })
	if len(targets) > 0 || len(added) > 0 {
		install := InstallCommand(targets, lockTimeout, down)
		switch {
		case len(added) > 0 && len(targets) == 0:
			// Only added packages: no install when none is missing.
			install = aptAdded(added, c.Optional) + "[ -z \"$apt_added\" ] || " + install + " $apt_added"
		case len(added) > 0:
			install = aptAdded(added, c.Optional) + install + " $apt_added"
		}
		s := step.Step{Name: "apt packages", Functions: aptFunctions, Apply: update + aptCandidateCheck(cands, added) + install,
			Preview: after + strings.Join(plan, "\n")}
		if !updates {
			// Without a cache refresh the candidates do not change: install
			// only what is missing or not at its version.
			s.Check = strings.Join(has, " &&\n  ")
			s.Preview = after + "plan_install=\n" + strings.Join(installs, "\n") + "\n" + strings.Join(plan, "\n")
		}
		steps = append(steps, s)
	}
	if len(added) > 0 {
		steps = append(steps, aptMarkManualStep(added))
	}
	for _, name := range heldOnce {
		own := slices.DeleteFunc(slices.Clone(cands), func(x Candidate) bool { return x.Name != name })
		steps = append(steps, step.Step{
			Name: "apt package " + name + " (held)", Functions: aptFunctions,
			Check:   "apt_has " + q(name) + " ''",
			Apply:   update + aptCandidateCheck(own, nil) + InstallCommand([]string{name}, lockTimeout, down),
			Preview: after + "apt_has " + q(name) + " '' || apt_plan " + q(name) + " ''",
		})
	}

	var holds strings.Builder
	for _, p := range sel.Packages {
		if slices.Contains(c.Added, p.Name) {
			// Its hold is the operator's.
			continue
		}
		if p.Hold {
			fmt.Fprintf(&holds, "if ! is_held %[1]s; then\n"+write+"  apt-mark hold %[1]s >/dev/null\n  log \"package %[2]s held\"\nfi\n", q(p.Name), p.Name)
		} else {
			// Release a hold that an earlier plan set.
			fmt.Fprintf(&holds, "if is_held %[1]s; then\n"+write+"  apt-mark unhold %[1]s >/dev/null\n  log \"package %[2]s released\"\nfi\n", q(p.Name), p.Name)
		}
	}
	held := decide(step.Step{Name: "apt holds", Functions: aptFunctions}, holds.String())
	held.Preview = strings.ReplaceAll(held.Preview, "is_held ", "apt_plan_held ")
	steps = append(steps, held,
		step.Step{Name: "apt versions", Functions: aptFunctions, EveryTime: true, Apply: strings.Join(expect, "\n")},
	)
	return steps, nil
}

// repositoryStep writes the files of a repository and removes those of the
// settings the plan dropped.
func repositoryStep(c Context, repo *config.AptRepository) (step.Step, error) {
	key, err := c.Plan.RepositoryKey(repo)
	if err != nil {
		return step.Step{}, err
	}
	armored := config.KeyIsArmored(key)
	keyring := KeyringPath(repo, armored)
	s := step.Step{
		Name: "apt repository " + repo.Name,
		Dirs: []step.Dir{{Path: KeyringsDir, Mode: 0o755}},
		Files: []step.File{
			{Path: keyring, Mode: 0o644, Content: key},
			{Path: SourcePath(repo), Mode: 0o644, Content: []byte(RenderSource(repo, keyring))},
		},
		// The keyring of the other format an earlier key left.
		Remove: []string{KeyringPath(repo, !armored)},
	}
	if repo.PinPriority != 0 {
		s.Dirs = append(s.Dirs, step.Dir{Path: PreferencesDir, Mode: 0o755})
		s.Files = append(s.Files, step.File{Path: PreferencesPath(repo), Mode: 0o644, Content: []byte(RenderPreferences(repo))})
	} else {
		s.Remove = append(s.Remove, PreferencesPath(repo))
	}
	if repo.Auth == nil {
		s.Remove = append(s.Remove, AuthPath(repo))
		return s, nil
	}
	password := repo.Auth.Password
	if c.Resolve != nil {
		if password, err = c.Resolve(password); err != nil {
			return step.Step{}, fmt.Errorf("repository %q: auth.password: %w", repo.Name, err)
		}
	}
	// apt reads auth.conf as tokens split at whitespace, with no quoting.
	if strings.ContainsAny(password, " \t\r\n") {
		return step.Step{}, fmt.Errorf("repository %q: auth.password must not contain whitespace (apt's auth.conf has no quoting)", repo.Name)
	}
	s.Secret = true
	s.Name = "apt repository " + repo.Name + " (with credentials)"
	s.Dirs = append(s.Dirs, step.Dir{Path: AuthDir, Mode: 0o755})
	s.Files = append(s.Files, step.File{Path: AuthPath(repo), Mode: 0o600, Content: []byte(RenderAuth(repo, password))})
	return s, nil
}

// aptRepositoryCheck asks for the source and the pin among the files of a
// repository. They decide which versions the repository offers.
func aptRepositoryCheck(repo *config.AptRepository, files []step.File) repositoryCheck {
	var same []string
	for _, f := range files {
		if f.Path == SourcePath(repo) || f.Path == PreferencesPath(repo) {
			same = append(same, sameContent("plan_same", f.Path, f.Content))
		}
	}
	if repo.PinPriority == 0 {
		same = append(same, "! "+hasFile(PreferencesPath(repo)))
	}
	return repositoryCheck{has: hasFile(SourcePath(repo)), same: "{ " + strings.Join(same, " && ") + "; }"}
}

// stampIndexes makes s, a step that writes the files of repositories,
// read their indexes with read whenever the files changed and again until
// a read succeeded: the check compares a digest of the files as the host
// has them with the stamp dir/name, which the apply writes after read. A
// failed read is so not forgotten once the files are in place. The digest
// is computed on the host, so it is on no command line.
func stampIndexes(s *step.Step, dir, name, read, done string) {
	q := connector.ShellQuote
	paths := make([]string, 0, len(s.Files))
	for _, f := range s.Files {
		paths = append(paths, q(f.Path))
	}
	stamp := q(path.Join(dir, name))
	digest := "cat -- " + strings.Join(paths, " ") + " 2>/dev/null | sha256sum"
	s.Dirs = append(s.Dirs, step.Dir{Path: dir, Mode: 0o700})
	s.Check = `[ "$(` + digest + `)" = "$(cat ` + stamp + ` 2>/dev/null)" ]`
	s.Apply = read + "\n" + digest + " >" + stamp + "\nlog " + q(done)
}

// aptDroppedRepositoriesStep removes the files of the deployer's
// repositories (source, keyrings, pin, credentials) that the plan no longer
// gives the node, so that a dropped repository does not stay configured.
func aptDroppedRepositoriesStep(keep []config.AptRepository) step.Step {
	var b strings.Builder
	b.WriteString("for f in " + SourcesDir + "/norca-*.sources " + KeyringsDir + "/norca-*.asc " + KeyringsDir + "/norca-*.gpg " +
		PreferencesDir + "/norca-*.pref " + AuthDir + "/norca-*.conf; do\n")
	b.WriteString("  [ -e \"$f\" ] || continue\n")
	if len(keep) > 0 {
		names := make([]string, 0, 5*len(keep))
		for i := range keep {
			r := &keep[i]
			names = append(names, path.Base(SourcePath(r)), path.Base(KeyringPath(r, true)), path.Base(KeyringPath(r, false)),
				path.Base(PreferencesPath(r)), path.Base(AuthPath(r)))
		}
		b.WriteString("  case ${f##*/} in\n  " + strings.Join(names, " | ") + ") continue ;;\n  esac\n")
	}
	b.WriteString(write + "  rm -f \"$f\"\n  echo \"removed $f\"\ndone")
	return decide(step.Step{Name: "apt repositories the plan dropped", Lines: true}, b.String())
}

// None is the driver of a node without a package manager (an immutable
// system, or host_facts.package_manager none): it installs nothing.
type None struct{}

var _ Manager = None{}

// Name implements Manager.
func (None) Name() string { return config.PackageManagerNone }

// Arch implements Manager.
func (None) Arch(goarch string) string { return goarch }

// Steps implements Manager: a selection that is not empty is an error.
func (None) Steps(sel *Selection, _ Context) ([]step.Step, error) {
	if sel.Empty() {
		return nil, nil
	}
	return nil, fmt.Errorf("the node has no package manager, but host_packages selects packages for it")
}

// Unsupported is the driver of a package manager the deployer does not
// drive: a selection that is not empty is an error.
type Unsupported struct{ Manager string }

// Name implements Manager.
func (u Unsupported) Name() string { return u.Manager }

// Arch implements Manager.
func (Unsupported) Arch(goarch string) string { return goarch }

// Steps implements Manager.
func (u Unsupported) Steps(sel *Selection, _ Context) ([]step.Step, error) {
	if sel.Empty() {
		return nil, nil
	}
	return nil, fmt.Errorf("the package manager %s is not supported yet", u.Manager)
}
