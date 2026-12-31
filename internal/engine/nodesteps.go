// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/artifacts"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	"github.com/bacanoo-io/norca-deployer/internal/platform/packages"
	"github.com/bacanoo-io/norca-deployer/internal/platform/selinux"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/platform/tuning"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The steps of a node that are no driver of their own: the directories,
// the norca binary and the CNI plugins. The SSH path (prepareNode) and the
// install script of a scaled machine (GenerateInstallScript) take them from
// here.

// nodeDirs are the directories of a node with the modes of the agent: those
// of a server, those of a client too, and the directories of the native
// application volumes when the client has them.
func nodeDirs(node *config.NodeConfig, paths *storage.ResolvedPaths, client bool) []step.Dir {
	dirs := []step.Dir{
		{Path: paths.BinDir, Mode: 0o755},
		{Path: paths.ConfigDir, Mode: 0o750},
		{Path: paths.DataDir, Mode: 0o750},
		{Path: paths.LogDir, Mode: 0o750},
		{Path: paths.TLSDir, Mode: 0o700},
	}
	if client {
		dirs = append(dirs, step.Dir{Path: paths.CNIBinDir, Mode: 0o755}, step.Dir{Path: paths.CNIConfigDir, Mode: 0o755})
		cs := node.ClientSettings
		if paths.AppsDir != "" && cs != nil && cs.NativeAppVolumes != nil && cs.NativeAppVolumes.EnableDefaults {
			dirs = append(dirs,
				step.Dir{Path: paths.AppsBinDir, Mode: 0o755}, step.Dir{Path: paths.AppsWorkDir, Mode: 0o770},
				step.Dir{Path: paths.AppsConfigDir, Mode: 0o750}, step.Dir{Path: paths.AppsDataDir, Mode: 0o750})
		}
	}
	// prepareWindowsDirs makes those that have rights of their own.
	var ruled []string
	if strings.EqualFold(node.Platform, "windows") {
		ruled = []string{paths.ConfigDir, paths.TLSDir, paths.DataDir, paths.LogDir}
	}
	res := make([]step.Dir, 0, len(dirs))
	for _, d := range dirs {
		if d.Path != "" && !slices.Contains(ruled, d.Path) {
			res = append(res, d)
		}
	}
	return res
}

// prepareWindowsDirs makes the directories of Norca on a Windows node and
// gives them their rights (doc/windows.md). The files that come later get the
// rights of their directory. The agent works on with the new rights, so this
// is no reason for a restart.
func (r *Runner) prepareWindowsDirs(t *target) error {
	if !t.isWindows() {
		return nil
	}
	service, err := windowsdir.ServiceAccount(t.conn, "norca")
	if err != nil {
		return fmt.Errorf("directories: %w", err)
	}
	dirs := windowsDirs(t)
	dirs.Service = service
	return r.runWindowsDirs(t, dirs, windowsdir.NorcaCommands, windowsdir.NorcaPreviews)
}

// ownWindowsUploads gives the files that this run uploaded into config_dir and
// tls_dir to the Administrators. It comes after the last of them.
func (r *Runner) ownWindowsUploads(t *target) error {
	if !t.isWindows() {
		return nil
	}
	return r.runWindowsDirs(t, windowsDirs(t), windowsdir.OwnUploads, windowsdir.OwnUploadsPreviews)
}

// windowsDirs are the directories of a Windows node that get rights of their
// own, and those of jobs that can be in them.
func windowsDirs(t *target) windowsdir.NorcaDirs {
	dirs := windowsdir.NorcaDirs{Config: t.paths.ConfigDir, TLS: t.paths.TLSDir, Data: t.paths.DataDir, Log: t.paths.LogDir}
	if cs := t.node.ClientSettings; cs != nil && t.needsClient() {
		if t.paths.AppsDir != "" && cs.NativeAppVolumes != nil && cs.NativeAppVolumes.EnableDefaults {
			dirs.Jobs = append(dirs.Jobs, t.paths.AppsDir)
		}
		for _, v := range cs.CustomHostVolumes {
			dirs.Jobs = append(dirs.Jobs, v.Path)
		}
	}
	return dirs
}

// runWindowsDirs runs the commands for the directories, or in a preview those
// that say what the commands would do: a command tests the rights and changes
// them in one.
func (r *Runner) runWindowsDirs(t *target, dirs windowsdir.NorcaDirs, commands, previews func(windowsdir.NorcaDirs) ([]string, error)) error {
	const name = "rights"
	preview := t.preview() != nil
	if preview {
		commands = previews
	}
	cmds, err := commands(dirs)
	if err != nil {
		return fmt.Errorf("directories: %w", err)
	}
	steps := make([]step.Step, 0, len(cmds))
	for _, cmd := range cmds {
		if preview {
			steps = append(steps, windowsdir.PreviewStep(name, cmd))
		} else {
			steps = append(steps, step.Step{Name: name, PowerShell: true, Lines: true, Apply: cmd, EveryTime: true})
		}
	}
	return windowsdir.AdviseNorca(r.runSteps(t, "directories", steps))
}

// dirsStep creates the directories of a node.
func dirsStep(dirs []step.Dir) step.Step {
	return step.Step{Name: "directories", Dirs: dirs}
}

// hostPackageBinaryStep links the norca binary that a host package
// installed into the bin directory, when the package put it elsewhere
// (/usr/bin/norca), and fails when there is none (release.source
// host-package). The bin directory's norca must be the package's file: a
// binary of another source there (the downloaded one of release.source
// official) would keep running whatever the package updates.
func hostPackageBinaryStep(bin, pkg string) step.Step {
	q := connector.ShellQuote
	const sameFile = "# dash, bash and busybox all have -ef, which POSIX does not name.\n" +
		"# shellcheck disable=SC3013"
	return step.Step{
		Name: "norca binary",
		// package_norca prints the norca binary of the package, as its
		// package manager lists its files; nothing when none lists it.
		Functions: "package_norca() {\n" +
			"  { dpkg -L " + q(pkg) + " 2>/dev/null || rpm -ql " + q(pkg) + " 2>/dev/null ||\n" +
			"    apk info -qL " + q(pkg) + " 2>/dev/null | sed 's|^|/|' || true; } | grep -E '/s?bin/norca$' | head -n 1\n" +
			"}",
		// One condition, no exit: the check runs inside if { ... } of
		// the executor and of the install script, which an exit would end.
		Check: "[ -x " + q(bin) + " ] && {\n" +
			"  p=$(package_norca)\n" +
			"  " + sameFile + "\n" +
			"  [ -z \"$p\" ] || [ " + q(bin) + " -ef \"$p\" ]\n" +
			"}",
		Apply: "found=$(package_norca)\n" +
			"[ -n \"$found\" ] || found=$(command -v norca || true)\n" +
			sameFile + "\n" +
			"if [ -n \"$found\" ] && ! [ \"$found\" -ef " + q(bin) + " ]; then\n" +
			"  ln -sf \"$found\" " + q(bin) + "\n" +
			"  log " + q(bin+" linked to ") + "\"$found\"\n" +
			"fi\n" +
			"[ -x " + q(bin) + " ] || die " + q("package "+pkg+" did not install an executable norca binary"),
		Restart: true,
	}
}

// binaryStep is the norca binary of a node over SSH: the file of the
// release (the musl build on Alpine), copied when the node has another one
// (on Windows staged as norca.exe.new for the restart).
func (r *Runner) binaryStep(t *target) (step.Step, error) {
	if r.plan.Release.Source == config.ReleaseHostPackage {
		return hostPackageBinaryStep(t.paths.BinDir+"/norca", r.plan.Release.Package), nil
	}
	goos, dest := "linux", t.paths.BinDir+"/norca"
	if t.isWindows() {
		goos, dest = "windows", t.paths.BinDir+`\norca.exe`
	}
	file, err := r.artifacts.NorcaBinary(r.abortCtx(), goos, t.node.Arch, t.libc())
	if err != nil {
		return step.Step{}, err
	}
	return step.Step{
		Name:    "norca binary",
		Files:   []step.File{{Path: dest, Mode: 0o755, Local: file.Path, SHA256: file.SHA256}},
		Restart: true,
	}, nil
}

// cniMarker holds the digest of the CNI archive that was unpacked.
func cniMarker(paths *storage.ResolvedPaths) string {
	return paths.CNIBinDir + "/.norca-deployer-cni.sha256"
}

// cniStep unpacks the CNI plugin archive into cni_bin_dir over SSH unless
// the same archive was unpacked before. The plugins run per allocation, so
// a new version needs no agent restart.
func (r *Runner) cniStep(t *target) (step.Step, error) {
	file, err := r.artifacts.CNIArchive(r.abortCtx(), t.node.Arch)
	if err != nil {
		return step.Step{}, err
	}
	q := connector.ShellQuote
	marker, archive := cniMarker(t.paths), cliStateDir+"/cni-plugins.tgz"
	return step.Step{
		Name:   "CNI plugins",
		Dirs:   []step.Dir{{Path: cliStateDir, Mode: 0o700}},
		Check:  "[ \"$(cat " + q(marker) + " 2>/dev/null)\" = " + q(file.SHA256) + " ]",
		Inputs: []step.File{{Path: archive, Mode: 0o600, Local: file.Path, SHA256: file.SHA256}},
		Apply: "tar -xzf " + q(archive) + " -C " + q(t.paths.CNIBinDir) + "\n" +
			"rm -f " + q(archive) + "\n" +
			"printf '%s\\n' " + q(file.SHA256) + " >" + q(marker) + "\n" +
			"chmod 0644 " + q(marker) + "\n" +
			"log " + q("CNI plugins "+r.plan.CNI.Version+" installed"),
	}, nil
}

// packageSelection is what the block of the node's package manager selects
// for it (apt for a node without facts); nothing for a manager without a
// block (checkFacts refused a plan that gives it packages in another one).
func packageSelection(plan *config.DeploymentPlan, t *target) *packages.Selection {
	manager := config.PackageManagerApt
	if t.facts != nil {
		manager = t.facts.PackageManager
	}
	sel, _ := packages.Block(plan.HostPackages, manager, t.node, t.isMaster)
	return sel
}

// defaultDrivers are the drivers of a node without facts: apt and systemd
// on Linux, the service manager of Windows.
func defaultDrivers(windows bool) *platform.Drivers {
	if windows {
		return &platform.Drivers{Packages: packages.None{}, Service: service.Windows{}, Tuning: tuning.Windows{}}
	}
	return &platform.Drivers{Packages: packages.Apt{}, Service: service.Systemd{}, Tuning: tuning.Linux{}}
}

// libc is the C library of the node, which the release binary must be
// built against: musl on Alpine, glibc elsewhere.
func (t *target) libc() string {
	if t.facts != nil && t.facts.Family == host.FamilyAlpine {
		return artifacts.LibcMusl
	}
	return artifacts.LibcGlibc
}

// serviceManager is the init system driver of the node: from its facts, or
// by its platform for a node the apply did not probe.
func (t *target) serviceManager() service.Manager {
	if t.drivers != nil {
		return t.drivers.Service
	}
	return service.For(t.isWindows())
}

// runSteps runs steps on a node and marks the node changed when a change
// needs the agent restarted; what names the steps in the error.
func (r *Runner) runSteps(t *target, what string, steps []step.Step) error {
	ex := &step.Executor{Conn: t.conn, Host: t.node.Host, Windows: t.isWindows(), Out: r.out()}
	changed, restart, err := ex.RunAll(r.abortCtx(), steps)
	t.wrote = t.wrote || changed
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	t.restartFor(restart, "the service changes")
	return nil
}

// restoreSELinuxLabels restores the SELinux labels of what the deployer
// wrote on a RHEL node whose SELinux labels files, when the apply changed
// something there.
func (r *Runner) restoreSELinuxLabels(t *target) error {
	f := t.facts
	if f == nil || f.Family != host.FamilyRHEL || !f.SELinuxActive() || !(t.wrote || t.changed) {
		return nil
	}
	paths := selinux.NodePaths(t.paths)
	// The TLS files and the configuration files of live migration.
	if r.libvirtSelects(t) && r.plan.Libvirt.MigrationOn() {
		if p, err := libvirt.ProfileFor(f); err == nil {
			paths.Recursive = append(paths.Recursive, libvirt.SELinuxPaths(p)...)
		}
	}
	if r.plan.VMSelects(t.node, t.isMaster) {
		paths.Recursive = append(paths.Recursive, tuning.VMModulesConfigPath)
	}
	return r.runSteps(t, "SELinux labels", []step.Step{selinux.RestoreStep(paths, false)})
}
