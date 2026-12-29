// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package packages

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/artifacts"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The files of the dnf driver.
const (
	RepoDir   = "/etc/yum.repos.d"
	RPMKeyDir = "/etc/pki/rpm-gpg"
	// RPMDir holds the .rpm files copied by the deployer.
	RPMDir = "/var/lib/norca-deployer/rpms"
	// VersionlockPlugin is the package of the versionlock command of dnf 4
	// (RHEL 9, RHEL 10); the versionlock of dnf5 is a command of dnf5.
	VersionlockPlugin = "python3-dnf-plugin-versionlock"
)

// DnfRepoID is the id of a repository in its file and on the command line
// of dnf.
func DnfRepoID(repo *config.DnfRepository) string { return "norca-" + repo.Name }

// RepoFilePath is the repository file of a repository.
func RepoFilePath(repo *config.DnfRepository) string {
	return fmt.Sprintf("%s/%s.repo", RepoDir, DnfRepoID(repo))
}

// RPMKeyPath is the key of a repository, named by gpgkey=.
func RPMKeyPath(repo *config.DnfRepository) string {
	return fmt.Sprintf("%s/%s.asc", RPMKeyDir, DnfRepoID(repo))
}

// RenderRepoFile renders the repository file: gpgcheck with the key of the
// repository, its priority and package filters, and its credentials
// (password is the resolved password; the file is then 0600).
func RenderRepoFile(repo *config.DnfRepository, password string) string {
	var sb strings.Builder
	sb.WriteString("# Managed by norca-deployer. Do not edit.\n")
	fmt.Fprintf(&sb, "[%s]\n", DnfRepoID(repo))
	fmt.Fprintf(&sb, "name=norca-deployer: %s\n", repo.Name)
	if repo.BaseURL != "" {
		fmt.Fprintf(&sb, "baseurl=%s\n", repo.BaseURL)
	} else {
		fmt.Fprintf(&sb, "metalink=%s\n", repo.Metalink)
	}
	sb.WriteString("enabled=1\n")
	sb.WriteString("gpgcheck=1\n")
	fmt.Fprintf(&sb, "gpgkey=file://%s\n", RPMKeyPath(repo))
	if repo.Priority != 0 {
		fmt.Fprintf(&sb, "priority=%d\n", repo.Priority)
	}
	if len(repo.Include) > 0 {
		fmt.Fprintf(&sb, "includepkgs=%s\n", strings.Join(repo.Include, " "))
	}
	if len(repo.Exclude) > 0 {
		fmt.Fprintf(&sb, "excludepkgs=%s\n", strings.Join(repo.Exclude, " "))
	}
	if repo.Auth != nil {
		fmt.Fprintf(&sb, "username=%s\npassword=%s\n", repo.Auth.Username, password)
	}
	return sb.String()
}

// SelectDnf filters the repositories and packages of the dnf block by the
// node's role and host.
func SelectDnf(dnf *config.DnfPackages, node *config.NodeConfig, isMaster bool) *Selection {
	sel := &Selection{}
	if dnf == nil {
		return sel
	}
	for _, r := range dnf.Repositories {
		if config.AppliesTo(r.Roles, nil, node, isMaster) {
			sel.DnfRepositories = append(sel.DnfRepositories, r)
		}
	}
	for _, p := range dnf.Install {
		if config.AppliesTo(p.Roles, p.Hosts, node, isMaster) {
			sel.Packages = append(sel.Packages, p)
		}
	}
	return sel
}

// DnfDowngradeCommand is the dnf call that takes a package (or the package
// of a local file) down to the version its target names.
const DnfDowngradeCommand = "dnf -y -q --setopt=install_weak_deps=False downgrade"

// DnfInstallCommand builds the dnf command line. targets are package specs
// (name or name-[epoch:]version-release) or absolute paths of local .rpm
// files; they are validated by the configuration loader and quoted here
// as well. Weak dependencies are not installed (as apt installs no
// recommended packages); refresh expires the metadata first.
func DnfInstallCommand(targets []string, refresh bool) string {
	args := []string{"dnf", "-y", "-q", "--setopt=install_weak_deps=False"}
	if refresh {
		args = append(args, "--refresh")
	}
	args = append(args, "install")
	for _, t := range targets {
		args = append(args, connector.ShellQuote(t))
	}
	return strings.Join(args, " ")
}

// dnfLockQueries are the shell functions that read the versionlock entries.
const dnfLockQueries = `# dnf_versionlock_ok is true when dnf has its versionlock command (dnf5, or
# dnf 4 with its plugin).
dnf_versionlock_ok() {
  dnf -q --disablerepo='*' versionlock list >/dev/null 2>&1
}

# dnf_locks prints the names of the packages a versionlock entry holds:
# dnf 4 lists NAME-EPOCH:VERSION-RELEASE.*, dnf5 "Package name: NAME". It
# prints nothing without the versionlock command.
dnf_locks() {
  dnf -q --disablerepo='*' versionlock list 2>/dev/null | awk '
    /^Package name: / { print $3; next }
    /^[#!]/ || NF != 1 { next }
    {
      n = split($1, part, "-")
      if (n < 3) next
      name = part[1]
      for (i = 2; i <= n - 2; i++) name = name "-" part[i]
      print name
    }'
}

`

// dnfRead is dnf for a query of a plan, which must not write into the cache.
// Without -C dnf 4 writes the list of the repositories whose metadata are old, its
// plugin for the completion of the shell keeps a database of all packages there,
// and dnf5 (build_cache) the metadata in the form of its solver. A dnf that does
// not know the plugin or the option only warns.
const dnfRead = "dnf -C -q --setopt=build_cache=0 --disableplugin=generate_completion_cache "

// dnfFunctions are the shell functions of the dnf steps. The versionlock
// commands are those of dnf 4 (its plugin) and dnf5 alike, with every
// repository disabled: they work on the installed packages, offline.
var dnfFunctions = `# dnf_busy prints another dnf, yum or rpm process, and is false when none
# runs. One that ended, and that its parent has not asked for yet (state Z),
# holds no lock.
dnf_busy() {
  for dnf_proc in /proc/[0-9]*; do
    { read -r dnf_comm <"$dnf_proc/comm"; } 2>/dev/null || continue
    case $dnf_comm in
    dnf | dnf-3 | dnf4 | dnf5 | yum | rpm | dnf-automatic)
      { read -r dnf_stat <"$dnf_proc/stat"; } 2>/dev/null || continue
      case ${dnf_stat##*) } in [ZXx]*) continue ;; esac
      echo "$dnf_comm (process ${dnf_proc#/proc/})"
      return 0
      ;;
    esac
  done
  return 1
}

# dnf_wait SECONDS waits until no other dnf, yum or rpm process runs, at
# most SECONDS: dnf 4 waits for its own lock without an end, and dnf and
# rpm stop at once on the lock of the rpm database.
dnf_wait() {
  dnf_waited=0
  while dnf_holder=$(dnf_busy); do
    [ "$dnf_waited" -lt "$1" ] || die "another package manager process, $dnf_holder, still runs after $1 seconds (host_packages.lock_timeout)"
    [ "$dnf_waited" -gt 0 ] || log "waiting for $dnf_holder to finish"
    sleep 2
    dnf_waited=$((dnf_waited + 2))
  done
}

# rpm_versions NAME prints the installed versions of a package as
# EPOCH:VERSION-RELEASE, one line per installed architecture.
rpm_versions() {
  rpm -q --qf '%{EPOCHNUM}:%{VERSION}-%{RELEASE}\n' "$1" 2>/dev/null | sed -n '/^[0-9][0-9]*:[^ ]*$/p'
}

# rpm_match VERSIONS WANTED is true when one of the versions
# (EPOCH:VERSION-RELEASE lines) is WANTED; a WANTED without an epoch matches
# the version of any epoch.
rpm_match() {
  case $2 in
  *:*) printf '%s\n' "$1" | grep -qxF -- "$2" ;;
  *) printf '%s\n' "$1" | sed 's/^[0-9]*://' | grep -qxF -- "$2" ;;
  esac
}

# rpm_has NAME VERSION is true when the package is installed (at VERSION,
# when one is given).
rpm_has() {
  rpm_v=$(rpm_versions "$1")
  [ -n "$rpm_v" ] && { [ -z "$2" ] || rpm_match "$rpm_v" "$2"; }
}

# rpm_field FILE FORMAT prints fields of an .rpm file (a query format of rpm).
rpm_field() {
  rpm -qp --qf "$2" "$1" 2>/dev/null
}

# rpm_check FILE NAME VERSION stops unless an .rpm holds the package NAME
# (at VERSION, when one is given).
rpm_check() {
  rpm_name=$(rpm_field "$1" '%{NAME}') || die "package $2: ${1##*/} is not a valid .rpm"
  rpm_fv=$(rpm_field "$1" '%{EPOCHNUM}:%{VERSION}-%{RELEASE}')
  [ "$rpm_name" = "$2" ] || die "package $2: ${1##*/} contains package $rpm_name"
  [ -z "$3" ] || rpm_match "$rpm_fv" "$3" || die "package $2: ${1##*/} has version $rpm_fv, expected $3"
}

# dnf_expect NAME VERSION stops unless the package is installed (at
# VERSION, when one is given).
dnf_expect() {
  rpm_v=$(rpm_versions "$1")
  [ -n "$rpm_v" ] || die "package $1 is not installed after dnf install"
  [ -z "$2" ] || rpm_match "$rpm_v" "$2" || die "package $1: version $(printf '%s' "$rpm_v" | tr '\n' ' ') installed, $2 requested"
  log "package $1 $(printf '%s\n' "$rpm_v" | sed '1!d;s/^0://')"
}

# dnf_require NAME VERSION FILE stops unless a package that the plan
# installs from a local .rpm file is installed: the install script of a
# machine cannot reach a file on the deployer machine.
dnf_require() {
  rpm_has "$1" "$2" || die "package $1${2:+ $2} is installed from the local file $3 on the deployer machine: install it into the image first"
}

` + dnfLockQueries + `# dnf_held NAME is true when the package is in the list of dnf_locks that
# the caller put into dnf_held_list.
dnf_held() {
  printf '%s\n' "$dnf_held_list" | grep -qxF -- "$1"
}

# dnf_lock NAME holds a package at its installed version.
dnf_lock() {
  dnf -q --disablerepo='*' versionlock add "$1" >/dev/null
}

# dnf_unlock NAME removes the versionlock entries of a package.
dnf_unlock() {
  dnf -q --disablerepo='*' versionlock delete "$1" >/dev/null
}

# dnf_same_repo FILE SHA256 is true when the node has a repository file with
# this content, whatever its login is.
dnf_same_repo() {
  case $(grep -v -e '^username=' -e '^password=' -- "$1" 2>/dev/null | sha256sum) in "$2 "*) ;; *) return 1 ;; esac
}

# dnf_plan NAME VERSION says in a plan what the install does with a package
# that is not as it must be. The version of the repositories comes from the
# metadata that the node has: a plan downloads none. dnf list obeys the
# priorities of the repositories, as the install does; a repoquery does not. A
# line of it is NAME.ARCH VERSION REPOSITORY.
dnf_plan() {
  dnf_to=$2
  if [ -z "$dnf_to" ] && [ -z "$plan_after" ]; then
    dnf_to=$(` + dnfRead + `list --available "$1" 2>/dev/null | awk -v p="$1." 'index($1, p) == 1 && substr($1, length(p) + 1) !~ /[.]/ && !n++ { print $2 }')
  fi
  plan_package "$1" "$(rpm_versions "$1" | sed '1!d;s/^0://')" "$dnf_to"
}

` + strings.NewReplacer("dnf_locks", "dnf_plan_locks", "dnf_versionlock_ok", "dnf_plan_versionlock_ok",
	"dnf -q ", dnfRead).Replace(dnfLockQueries) + planFunctions

// dnfMarkUserStep marks the packages of the libvirt block (Added) that dnf
// installed as a dependency of another package as user-installed (decided
// 2026-12-06): dnf autoremove and the removal of that package leave them.
// The reasons are read from the installed packages only (dnf 4 writes
// dependency and weak-dependency, dnf5 Dependency and Weak Dependency); dnf
// 4 marks with "mark install", dnf5 with "mark user". It changes no
// version, and reports a change only when it marks one.
func dnfMarkUserStep(names []string, wait string) step.Step {
	s := decide(step.Step{Name: "dnf packages marked user-installed", Lines: true, Functions: dnfFunctions},
		write+wait+
			write+"dnf_mark=install\n"+
			write+"if dnf --version 2>/dev/null | head -n 1 | grep -q '^dnf5'; then\n"+
			write+"  dnf_mark=user\n"+
			write+"fi\n"+
			"for dnf_p in $(dnf -q --disablerepo='*' repoquery --installed --qf '%{name} %{reason}\\n' "+quoteNames(names)+" 2>/dev/null |\n"+
			"  awk 'NF >= 2 && tolower($2) ~ /^(dependency|weak)/ { print $1 }'); do\n"+
			write+"  dnf -y -q --disablerepo='*' mark \"$dnf_mark\" \"$dnf_p\"\n"+
			"  log \"package $dnf_p marked as user-installed (it came as a dependency)\"\n"+
			"  echo \"changed $dnf_p\"\ndone")
	s.Preview = strings.Replace(s.Preview, "dnf -q ", dnfRead, 1)
	return s
}

// Dnf is the driver of dnf (dnf 4 and dnf5).
type Dnf struct{}

var _ Manager = Dnf{}

// Name implements Manager.
func (Dnf) Name() string { return config.PackageManagerDnf }

// Arch implements Manager: the RPM names.
func (Dnf) Arch(goarch string) string { return config.RPMArch(goarch) }

// Steps implements Manager. The steps are: dnf is there; per repository its
// key and file, and the metadata of the repository when they changed; the
// files of the repositories the plan no longer gives the node are removed;
// the local .rpm files (copied and checked over SSH, required to be
// installed in the install script); dnf install of the packages that are
// missing or not at their version (a package without a version is installed
// once: dnf 4 upgrades an installed package that an install names, dnf5 does
// not, so only the missing ones are named);
// the versionlock command when a package is held; the holds; the check of
// the installed versions. Every dnf call waits for the other package
// manager processes first, at most host_packages.lock_timeout.
func (Dnf) Steps(sel *Selection, c Context) ([]step.Step, error) {
	if sel.Empty() {
		// The repositories an earlier plan gave the node; a new machine
		// has none.
		if c.Script {
			return nil, nil
		}
		return []step.Step{droppedRepositoriesStep(nil)}, nil
	}
	hp := c.Plan.HostPackages
	if hp == nil {
		// A plan without host_packages: the packages of the libvirt block.
		hp = &config.HostPackages{}
	}
	lockTimeout := hp.LockTimeout
	if lockTimeout <= 0 {
		lockTimeout = DefaultLockTimeout
	}
	wait := fmt.Sprintf("dnf_wait %d\n", lockTimeout)
	steps := []step.Step{decide(step.Step{Name: "dnf"},
		"if ! command -v dnf >/dev/null 2>&1 || ! command -v rpm >/dev/null 2>&1; then\n"+
			"  die \"host_packages.dnf need a node with dnf and rpm\"\nfi")}
	for i := range sel.DnfRepositories {
		s, err := dnfRepositoryStep(c, &sel.DnfRepositories[i], wait)
		if err != nil {
			return nil, err
		}
		steps = append(steps, s)
	}
	steps = append(steps, droppedRepositoriesStep(sel.DnfRepositories))
	if len(sel.Packages) == 0 {
		return steps, nil
	}
	q := connector.ShellQuote

	// installs are the packages of dnf install: the quoted name, the shell
	// word of the version to find installed, and the quoted target of a
	// package with a version (a file has one), which is downgraded to it.
	type install struct{ name, version, downgrade string }
	repos := make([]repositoryCheck, 0, len(sel.DnfRepositories))
	kept := make([]string, 0, len(sel.DnfRepositories))
	for i := range sel.DnfRepositories {
		// Another login leaves the packages of a repository as they are, and
		// the password belongs into no command.
		repo := sel.DnfRepositories[i]
		file := RepoFilePath(&repo)
		repo.Auth = nil
		kept = append(kept, path.Base(file))
		repos = append(repos, repositoryCheck{has: hasFile(file), same: sameContent("dnf_same_repo", file, []byte(RenderRepoFile(&repo, "")))})
	}
	// plan are the lines of the preview, one per package: the condition of the
	// check, and what is said without it.
	// missing are the packages that an install names only when they are missing,
	// chosen at run time (dnfMissing).
	var targets, has, expect, added, missing, plan []string
	var installs []install
	for i := range sel.Packages {
		p := &sel.Packages[i]
		if slices.Contains(c.Added, p.Name) {
			// A package of the libvirt block: installed only when missing; its
			// versionlock stays the operator's.
			added = append(added, p.Name)
			missing = append(missing, p.Name)
			has = append(has, "rpm_has "+q(p.Name)+" ''")
			plan = append(plan, has[len(has)-1]+" || dnf_plan "+q(p.Name)+" ''")
			expect = append(expect, "dnf_expect "+q(p.Name)+" ''")
			continue
		}
		if p.File == "" {
			spec := p.Name
			if p.Version != "" {
				spec += "-" + p.Version
				targets = append(targets, spec)
			} else {
				missing = append(missing, p.Name)
			}
			has = append(has, "rpm_has "+q(p.Name)+" "+q(p.Version))
			plan = append(plan, has[len(has)-1]+" || dnf_plan "+q(p.Name)+" "+q(p.Version))
			expect = append(expect, "dnf_expect "+q(p.Name)+" "+q(p.Version))
			in := install{name: q(p.Name), version: q(p.Version)}
			if p.Version != "" {
				in.downgrade = q(spec)
			}
			installs = append(installs, in)
			continue
		}
		local := c.Plan.RPMFile(p, c.Arch)
		if c.Script {
			// The machine cannot reach the file: it must be in the image.
			steps = append(steps, step.Step{
				Name: "dnf package " + p.Name, Functions: dnfFunctions, EveryTime: true,
				Apply: "dnf_require " + q(p.Name) + " " + q(p.Version) + " " + q(filepath.Base(local)),
			})
			expect = append(expect, "dnf_expect "+q(p.Name)+" "+q(p.Version))
			continue
		}
		sum, err := artifacts.FileSHA256(local)
		if err != nil {
			return nil, fmt.Errorf("package %q: %w", p.Name, err)
		}
		if p.SHA256 != "" && !strings.EqualFold(sum, p.SHA256) {
			return nil, fmt.Errorf("package %q: %s has sha256 %s, expected %s", p.Name, local, sum, p.SHA256)
		}
		remote := path.Join(RPMDir, filepath.Base(local))
		steps = append(steps, step.Step{
			Name:      "dnf package file " + filepath.Base(local),
			Dirs:      []step.Dir{{Path: RPMDir, Mode: 0o755}},
			Files:     []step.File{{Path: remote, Mode: 0o644, Local: local, SHA256: sum}},
			Functions: dnfFunctions,
			Apply:     "rpm_check " + q(remote) + " " + q(p.Name) + " " + q(p.Version),
			EveryTime: true,
		})
		targets = append(targets, remote)
		// The version of the file is the one to find installed.
		version := `"$(rpm_field ` + q(remote) + ` '%{EPOCHNUM}:%{VERSION}-%{RELEASE}')"`
		has = append(has, "rpm_has "+q(p.Name)+" "+version)
		plan = append(plan, planFile("rpm_has", "dnf_plan", p, remote, sum, has[len(has)-1]))
		expect = append(expect, "dnf_expect "+q(p.Name)+" "+version)
		installs = append(installs, install{name: q(p.Name), version: version, downgrade: q(remote)})
	}

	if len(targets) > 0 || len(missing) > 0 {
		var apply strings.Builder
		apply.WriteString(wait)
		refresh := sel.NeedsIndex() && (hp.UpdateCache == nil || *hp.UpdateCache)
		if cands := checkedCandidates(sel, c.Candidates); len(cands) > 0 {
			// The candidates are read from the refreshed metadata, before
			// the install: the refresh runs first, not in the install.
			if refresh {
				apply.WriteString("dnf -q --refresh makecache >/dev/null\n")
				refresh = false
			}
			apply.WriteString(dnfCandidateCheck(cands))
		}
		// A versionlock entry hides the other versions of a package (dnf5
		// even the one of a local file): the entries of the packages that
		// change are removed before, and the holds step sets them again.
		apply.WriteString("dnf_held_list=$(dnf_locks)\n")
		for _, in := range installs {
			fmt.Fprintf(&apply, "if ! rpm_has %[1]s %[2]s && dnf_held %[1]s; then\n  dnf_unlock %[1]s\nfi\n", in.name, in.version)
		}
		switch {
		case len(missing) == 0:
			apply.WriteString(DnfInstallCommand(targets, refresh))
		case len(targets) == 0:
			// No install when none is missing.
			apply.WriteString(dnfMissing(missing) + "[ -z \"$dnf_added\" ] || " + DnfInstallCommand(nil, refresh) + " $dnf_added")
		default:
			apply.WriteString(dnfMissing(missing) + DnfInstallCommand(targets, refresh) + " $dnf_added")
		}
		// dnf install does not go down to a lower version (dnf 4 may, dnf5
		// does not): a package still at another version is newer, and dnf
		// downgrade, the way of both, takes it to the plan's.
		for _, in := range installs {
			if in.downgrade != "" {
				fmt.Fprintf(&apply, "\nif rpm_has %[1]s '' && ! rpm_has %[1]s %[2]s; then"+"\n  "+DnfDowngradeCommand+" %[3]s"+"\nfi",
					in.name, in.version, in.downgrade)
			}
		}
		steps = append(steps, step.Step{
			Name: "dnf packages", Functions: dnfFunctions,
			// Install what is missing or not at its version.
			Check:   strings.Join(has, " &&\n  "),
			Apply:   apply.String(),
			Preview: planAfter(planDropped([]string{RepoDir + "/norca-*.repo"}, kept), repos) + strings.Join(plan, "\n"),
		})
	}

	if len(added) > 0 {
		steps = append(steps, dnfMarkUserStep(added, wait))
	}

	var holds strings.Builder
	anyHold := false
	holds.WriteString("dnf_held_list=$(dnf_locks)\n")
	for _, p := range sel.Packages {
		if slices.Contains(c.Added, p.Name) {
			// Its versionlock is the operator's.
			continue
		}
		if p.Hold {
			anyHold = true
			fmt.Fprintf(&holds, "if ! dnf_held %[1]s; then\n"+write+"  dnf_lock %[1]s\n  log \"package %[2]s held\"\nfi\n", q(p.Name), p.Name)
		} else {
			// Release a hold that an earlier plan set.
			fmt.Fprintf(&holds, "if dnf_held %[1]s; then\n"+write+"  dnf_unlock %[1]s\n  log \"package %[2]s released\"\nfi\n", q(p.Name), p.Name)
		}
	}
	if anyHold {
		steps = append(steps, step.Step{
			Name:      "dnf versionlock",
			Functions: dnfFunctions,
			Check:     "dnf_versionlock_ok",
			Preview:   "dnf_plan_versionlock_ok || log 'dnf versionlock'",
			Apply: wait +
				"if dnf --version 2>/dev/null | head -n 1 | grep -q '^dnf5'; then\n" +
				"  dnf -y -q install 'dnf5-command(versionlock)'\nelse\n" +
				"  dnf -y -q install " + VersionlockPlugin + "\nfi\n" +
				"dnf_versionlock_ok || die \"dnf has no versionlock command after the install of its plugin\"\n" +
				"log \"versionlock of dnf installed\"",
		})
	}
	// A plan does not wait for another dnf: it only reads the list.
	held := decide(step.Step{Name: "dnf holds", Functions: dnfFunctions}, write+wait+holds.String())
	held.Preview = strings.Replace(held.Preview, "$(dnf_locks)", "$(dnf_plan_locks)", 1)
	steps = append(steps, held,
		step.Step{Name: "dnf versions", Functions: dnfFunctions, EveryTime: true, Apply: strings.Join(expect, "\n")},
	)
	return steps, nil
}

// dnfMissing sets dnf_added to the packages without a version that the install
// names: those that are missing. An installed one stays at its version, as the
// plan names none, and the VM hosts get no unplanned upgrade of qemu or
// libvirt. The names are those of the table of the libvirt block or checked by
// the configuration loader, without shell characters.
func dnfMissing(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = connector.ShellQuote(n)
	}
	return "dnf_added=\n" +
		"# shellcheck disable=SC2041 # the list can be one name\n" +
		"for dnf_p in " + strings.Join(quoted, " ") + "; do\n" +
		"  rpm_has \"$dnf_p\" '' || dnf_added=\"$dnf_added $dnf_p\"\ndone\n" +
		"# shellcheck disable=SC2086 # one word per package\n"
}

// dnfCandidateCheck stops unless every package is installed or has a
// candidate in the enabled repositories.
func dnfCandidateCheck(cands []Candidate) string {
	q := connector.ShellQuote
	var b strings.Builder
	for _, c := range cands {
		fmt.Fprintf(&b, "if ! rpm_has %[1]s ''; then\n  dnf_c=$(dnf -q repoquery --latest-limit 1 %[1]s || true)\n  [ -n \"$dnf_c\" ] || die %[2]s\nfi\n",
			q(c.Name), q(candidateMessage(c)))
	}
	return b.String()
}

// dnfRepositoryStep writes the key and the file of a repository and reads
// its metadata when they changed.
func dnfRepositoryStep(c Context, repo *config.DnfRepository, wait string) (step.Step, error) {
	key, err := c.Plan.DnfRepositoryKey(repo)
	if err != nil {
		return step.Step{}, err
	}
	s := step.Step{
		Name:      "dnf repository " + repo.Name,
		Dirs:      []step.Dir{{Path: RPMKeyDir, Mode: 0o755}, {Path: RepoDir, Mode: 0o755}},
		Functions: dnfFunctions,
	}
	mode, password := os.FileMode(0o644), ""
	if repo.Auth != nil {
		password = repo.Auth.Password
		if c.Resolve != nil {
			if password, err = c.Resolve(password); err != nil {
				return step.Step{}, fmt.Errorf("repository %q: auth.password: %w", repo.Name, err)
			}
		}
		if strings.ContainsAny(password, "\r\n") {
			return step.Step{}, fmt.Errorf("repository %q: auth.password must be one line", repo.Name)
		}
		// The credentials are in the repository file.
		mode = 0o600
		s.Secret = true
		s.Name += " (with credentials)"
	}
	s.Files = []step.File{
		{Path: RPMKeyPath(repo), Mode: 0o644, Content: key},
		{Path: RepoFilePath(repo), Mode: mode, Content: []byte(RenderRepoFile(repo, password))},
	}
	stampIndexes(&s, DnfIndexDir, repo.Name, wait+"dnf -q makecache --repo="+connector.ShellQuote(DnfRepoID(repo))+" >/dev/null",
		"repository "+repo.Name+": metadata read")
	return s, nil
}

// droppedRepositoriesStep removes the repository files (and keys) of the
// deployer that the plan no longer gives the node, so that a dropped
// repository does not stay enabled.
func droppedRepositoriesStep(keep []config.DnfRepository) step.Step {
	var b strings.Builder
	b.WriteString("for f in " + RepoDir + "/norca-*.repo " + RPMKeyDir + "/norca-*.asc; do\n")
	b.WriteString("  [ -e \"$f\" ] || continue\n")
	if len(keep) > 0 {
		names := make([]string, 0, 2*len(keep))
		for i := range keep {
			names = append(names, path.Base(RepoFilePath(&keep[i])), path.Base(RPMKeyPath(&keep[i])))
		}
		b.WriteString("  case ${f##*/} in\n  " + strings.Join(names, " | ") + ") continue ;;\n  esac\n")
	}
	b.WriteString(write + "  rm -f \"$f\"\n  echo \"removed $f\"\ndone")
	return decide(step.Step{Name: "dnf repositories the plan dropped", Lines: true}, b.String())
}
