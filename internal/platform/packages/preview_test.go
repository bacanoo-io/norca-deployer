// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package packages

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// pkgNode is a node below a temporary directory. The commands of the steps run
// in a shell of this machine, with stubs for the package manager that keep
// what is installed in the directory db: a file per package and property. So
// a preview can be compared with what the steps then do.
type pkgNode struct {
	t     *testing.T
	root  string
	bin   string
	shell []string
	fix   *strings.Replacer
	modes map[string]os.FileMode
}

var (
	_ connector.Connector = (*pkgNode)(nil)
	_ connector.Chmoder   = (*pkgNode)(nil)
)

// newPkgNode makes a node; the stubs find db in $DB.
func newPkgNode(t *testing.T, shell []string, stubs map[string]string) *pkgNode {
	t.Helper()
	n := &pkgNode{t: t, root: t.TempDir(), shell: shell, modes: map[string]os.FileMode{}}
	posix := shelltest.Path(n.root)
	n.fix = strings.NewReplacer("/etc/", posix+"/etc/", "/var/lib/norca-deployer", posix+"/deployer", "/lib/apk/", posix+"/lib/apk/")
	bodies := map[string]string{}
	for name, body := range stubs {
		bodies[name] = "DB='" + posix + "/db'\n" + n.fix.Replace(body)
	}
	n.bin = shelltest.Commands(t, bodies)
	for _, d := range []string{"etc", "deployer", "db/installed", "db/candidate", "db/next", "db/held", "db/auto"} {
		if err := os.MkdirAll(filepath.Join(n.root, d), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	return n
}

// disk is the place of a path of the node.
func (n *pkgNode) disk(path string) string {
	if rest, ok := strings.CutPrefix(path, "/var/lib/norca-deployer"); ok {
		path = "/deployer" + rest
	}
	return filepath.Join(n.root, filepath.FromSlash(path))
}

func (n *pkgNode) put(path, content string) {
	n.t.Helper()
	if err := os.MkdirAll(filepath.Dir(n.disk(path)), 0o750); err != nil {
		n.t.Fatal(err)
	}
	if err := os.WriteFile(n.disk(path), []byte(content), 0o600); err != nil {
		n.t.Fatal(err)
	}
}

func (n *pkgNode) ExecuteCommand(cmd string) (string, error) {
	out, err := shelltest.Run(n.t, n.shell, n.bin, n.fix.Replace(cmd))
	// The answers name the paths of the node.
	posix := shelltest.Path(n.root)
	out = strings.ReplaceAll(strings.ReplaceAll(out, posix+"/deployer", "/var/lib/norca-deployer"), posix, "")
	return out, err
}

func (n *pkgNode) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	data, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	n.put(dest, string(data))
	return n.Chmod(strings.TrimSuffix(dest, connector.PendingSuffix), mode)
}

func (n *pkgNode) ReadFile(p string) ([]byte, error) { return os.ReadFile(n.disk(p)) }

func (n *pkgNode) FileExists(p string) (bool, error) {
	_, err := os.Stat(n.disk(p))
	return err == nil, nil
}

func (n *pkgNode) MkdirAll(p string, mode os.FileMode) error {
	if mode != 0 {
		n.modes[p] = mode
	}
	return os.MkdirAll(n.disk(p), 0o750)
}

func (n *pkgNode) FileMode(p string) (os.FileMode, error) {
	if _, err := os.Stat(n.disk(p)); err != nil {
		return 0, os.ErrNotExist
	}
	return n.modes[p], nil
}

func (n *pkgNode) Chmod(p string, mode os.FileMode) error { n.modes[p] = mode; return nil }

func (n *pkgNode) Close() error { return nil }

// tree lists the files with their content.
func (n *pkgNode) tree() string {
	n.t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(n.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		var content []byte
		if !d.IsDir() {
			if content, err = os.ReadFile(p); err != nil {
				return err
			}
		}
		fmt.Fprintf(&b, "%s %q\n", p, content)
		return nil
	})
	if err != nil {
		n.t.Fatal(err)
	}
	return b.String()
}

// preview runs the steps over a preview, which must leave the node as it is,
// and returns the changes of the commands: those of the files are the
// Executor's, which its package tests.
func (n *pkgNode) preview(steps []step.Step) []string {
	n.t.Helper()
	before := n.tree()
	p := connector.Preview(n)
	var out strings.Builder
	if _, _, err := (&step.Executor{Conn: p, Host: "node", Out: &out}).RunAll(n.t.Context(), steps); err != nil {
		n.t.Fatalf("the preview: %v\n%s", err, out.String())
	}
	if after := n.tree(); after != before {
		n.t.Errorf("the preview changed the node:\n%s\nbefore:\n%s", after, before)
	}
	var res []string
	for _, c := range p.Changes() {
		if !c.EveryTime && !c.Dir && c.Kind != connector.ChangeCreate {
			res = append(res, string(c.Kind)+" "+c.What)
		}
	}
	return res
}

// check compares a preview with want, applies the steps, and then a preview
// must be empty. It returns the output of the apply.
func (n *pkgNode) check(steps []step.Step, want ...string) string {
	n.t.Helper()
	if got := n.preview(steps); !slices.Equal(got, want) {
		n.t.Errorf("the preview says:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var out strings.Builder
	if _, _, err := (&step.Executor{Conn: n, Host: "node", Out: &out}).RunAll(n.t.Context(), steps); err != nil {
		n.t.Fatalf("the apply: %v\n%s", err, out.String())
	}
	if got := n.preview(steps); len(got) != 0 {
		n.t.Errorf("a preview after the apply:\n%s", strings.Join(got, "\n"))
	}
	return out.String()
}

// aptStubs are apt and dpkg on the files of db. An update gives the packages
// of next a candidate; a .deb file has its name and version as text.
var aptStubs = map[string]string{
	"dpkg-query": `for name in "$@"; do :; done
if [ -f "$DB/installed/$name" ]; then echo "install ok installed $(cat "$DB/installed/$name")"; fi`,
	"dpkg-deb": `read -r name version <"$2" || exit 1
case $3 in Package) echo "$name" ;; *) echo "$version" ;; esac`,
	"apt-cache": `if [ -f "$DB/candidate/$2" ]; then echo "$2:"; echo "  Candidate: $(cat "$DB/candidate/$2")"; fi`,
	"apt-mark": `do=$1; shift
case $do in
showhold) ls "$DB/held" ;;
hold) : >"$DB/held/$1" ;;
unhold) rm "$DB/held/$1" ;;
manual) rm "$DB/auto/$1" ;;
showauto) for p in "$@"; do if [ -f "$DB/auto/$p" ]; then echo "$p"; fi; done ;;
esac`,
	"apt-get": `do=$1; shift
if [ "$do" = update ]; then
  for f in "$DB/next"/*; do if [ -f "$f" ]; then cp "$f" "$DB/candidate/"; fi; done
  exit 0
fi
while [ $# -gt 0 ]; do
  case $1 in
  -o) shift ;;
  -*) ;;
  /*) read -r name version <"$1"; echo "$version" >"$DB/installed/$name" ;;
  *=*) echo "${1#*=}" >"$DB/installed/${1%%=*}" ;;
  *) cat "$DB/candidate/$1" >"$DB/installed/$1" || exit 100 ;;
  esac
  shift
done`,
}

func aptSteps(t *testing.T, hp *config.HostPackages, c Context) []step.Step {
	t.Helper()
	c.Plan, c.Arch = &config.DeploymentPlan{HostPackages: hp}, "amd64"
	sel := Select(hp.Apt, testNode, false)
	for _, name := range c.Added {
		sel.Packages = append(sel.Packages, config.HostPackage{Name: name})
	}
	steps, err := Apt{}.Steps(sel, c)
	if err != nil {
		t.Fatal(err)
	}
	return steps
}

func TestAptPreview(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		hp := testHostPackages()
		hp.Apt.Install = append(hp.Apt.Install, config.HostPackage{Name: "agent", Hold: true})
		n := newPkgNode(t, shell, aptStubs)
		n.put("/db/next/jq", "1.7-1\n")
		n.put("/db/next/agent", "2.0\n")
		n.put("/db/installed/norca-redis", "7.0\n")
		n.put("/db/held/jq", "")
		n.put(SourcesDir+"/norca-old.sources", "")

		// A new repository: the versions are not known yet.
		n.check(aptSteps(t, hp, Context{}),
			"delete "+SourcesDir+"/norca-old.sources",
			"run package norca-redis 7.0 becomes 8.0.2-1norca1",
			"run package jq is installed, version known after the repository is added",
			"run package agent is installed, version known after the repository is added",
			"run package norca-redis held", "run package jq released", "run package agent held")

		// The repository is there. jq follows its candidate, agent is held.
		n.put("/db/candidate/jq", "1.8-1\n")
		n.put("/db/next/jq", "1.8-1\n")
		n.put("/db/candidate/agent", "3.0\n")
		n.put("/db/next/agent", "3.0\n")
		n.put("/db/candidate/tree", "2.1\n")
		hp.Apt.Install = append(hp.Apt.Install, config.HostPackage{Name: "tree"}, config.HostPackage{Name: "late"})
		n.put("/db/next/late", "1\n")
		n.check(aptSteps(t, hp, Context{}),
			"run package jq 1.7-1 becomes 1.8-1",
			"run package tree 2.1 is installed",
			"run package late is installed, version known after the indexes are read")

		// Without update_cache an installed package stays as it is.
		off := false
		hp.UpdateCache = &off
		n.put("/db/candidate/jq", "1.9-1\n")
		n.put("/db/candidate/less", "643\n")
		n.check(aptSteps(t, hp, Context{}), "run apt repository internal") // its indexes are read once
		hp.Apt.Install = append(hp.Apt.Install, config.HostPackage{Name: "less"})
		n.check(aptSteps(t, hp, Context{}), "run package less 643 is installed")
	})
}

// The packages of the libvirt block are installed when they are missing, an
// optional one only with a candidate, and marked when they came as a
// dependency.
func TestAptPreview_Added(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newPkgNode(t, shell, aptStubs)
		n.put("/db/installed/qemu", "8.0\n")
		n.put("/db/auto/qemu", "")
		n.put("/db/candidate/qemu", "9.0\n")
		n.put("/db/candidate/libvirt0", "10.0\n")
		n.check(aptSteps(t, &config.HostPackages{Apt: &config.AptPackages{}},
			Context{Added: []string{"qemu", "libvirt0", "lock"}, Optional: []string{"lock"}, Candidates: []Candidate{{"libvirt0", "main"}}}),
			"run package libvirt0 10.0 is installed",
			"update apt packages marked manual: qemu")
	})
}

// localFile writes a package file of the plan, with its name and version.
func localFile(t *testing.T, name, version string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name+".pkg")
	if err := os.WriteFile(p, []byte(name+" "+version+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// testLocalFilePreview: the file of a package is on the node only after the
// apply. A preview knows the version that the plan names, or that of the same
// file which the node has already.
func testLocalFilePreview(t *testing.T, stubs map[string]string, steps func(t *testing.T, p config.HostPackage) []step.Step) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newPkgNode(t, shell, stubs)
		file := localFile(t, "one", "1.0")
		n.check(steps(t, config.HostPackage{Name: "one", File: file}), "run package one is installed from the file one.pkg")
		n.check(steps(t, config.HostPackage{Name: "one", File: file, Version: "1.0"}))
		if err := os.RemoveAll(n.disk("/var/lib/norca-deployer")); err != nil {
			t.Fatal(err)
		}
		n.check(steps(t, config.HostPackage{Name: "one", File: file, Version: "1.0"})) // the copy alone

		// Another content under the same name.
		if err := os.WriteFile(file, []byte("one 2.0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		n.check(steps(t, config.HostPackage{Name: "one", File: file}), "update "+n.fileDir(steps(t, config.HostPackage{Name: "one", File: file}))+"/one.pkg",
			"run package one is installed from the file one.pkg")
		if err := os.WriteFile(file, []byte("one 3.0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		n.check(steps(t, config.HostPackage{Name: "one", File: file, Version: "3.0"}), "update "+n.fileDir(steps(t, config.HostPackage{Name: "one", File: file}))+"/one.pkg",
			"run package one 2.0 becomes 3.0")
	})
}

// fileDir is the directory of the package files in the steps.
func (n *pkgNode) fileDir(steps []step.Step) string {
	n.t.Helper()
	for _, s := range steps {
		if len(s.Files) == 1 && s.Files[0].Local != "" {
			return s.Dirs[0].Path
		}
	}
	n.t.Fatal("no step with a package file")
	return ""
}

func TestAptPreview_LocalFile(t *testing.T) {
	testLocalFilePreview(t, aptStubs, func(t *testing.T, p config.HostPackage) []step.Step {
		return aptSteps(t, &config.HostPackages{Apt: &config.AptPackages{Install: []config.HostPackage{p}}}, Context{})
	})
}

// dnfNodeStubs are dnf and rpm on the files of db: a makecache or an install gives
// the packages of next a candidate.
var dnfNodeStubs = map[string]string{
	"rpm": `case $1 in
-q) if [ -f "$DB/installed/$4" ]; then cat "$DB/installed/$4"; else echo "package $4 is not installed"; exit 1; fi ;;
-qp)
  read -r name version <"$4" || exit 1
  case $3 in '%{NAME}') printf %s "$name" ;; *) printf %s "0:$version" ;; esac ;;
esac`,
	"dnf": `cached=
if [ "$1" = --version ]; then echo 4.14.0; exit 0; fi
while :; do case $1 in -C) cached=1 ;; --refresh | -*) ;; *) break ;; esac; shift; done
do=$1; shift
update() { for f in "$DB/next"/*; do if [ -f "$f" ]; then cp "$f" "$DB/candidate/"; fi; done; }
case $do in
versionlock)
  case $1 in
  list) for f in "$DB/held"/*; do if [ -f "$f" ]; then echo "${f##*/}-0:$(cat "$f").*"; fi; done ;;
  add) sed 's/^[0-9]*://' "$DB/installed/$2" >"$DB/held/$2" ;;
  delete) rm "$DB/held/$2" ;;
  esac ;;
makecache) update ;;
mark) rm "$DB/auto/$2" ;;
repoquery)
  if [ "$1" = --installed ]; then
    shift 3
    for p in "$@"; do if [ -f "$DB/auto/$p" ]; then echo "$p dependency"; else echo "$p user"; fi; done
    exit 0
  fi
  [ -n "$cached" ] || update
  for name in "$@"; do :; done
  if [ -f "$DB/candidate/$name" ]; then cat "$DB/candidate/$name"; fi ;;
install | downgrade)
  update
  for p in "$@"; do
    case $p in
    /*) read -r name version <"$p"; echo "0:$version" >"$DB/installed/$name"; continue ;;
    esac
    if [ -f "$DB/candidate/$p" ]; then
      [ -f "$DB/installed/$p" ] || echo "0:$(cat "$DB/candidate/$p")" >"$DB/installed/$p"
      continue
    fi
    name=${p%-*-*} version=${p#"${p%-*-*}"-}
    case $version in *:*) ;; *) version=0:$version ;; esac
    echo "$version" >"$DB/installed/$name"
  done ;;
esac`,
}

func dnfSteps(t *testing.T, hp *config.HostPackages, c Context) []step.Step {
	t.Helper()
	c.Plan, c.Arch = &config.DeploymentPlan{HostPackages: hp}, "amd64"
	sel := SelectDnf(hp.Dnf, testNode, false)
	for _, name := range c.Added {
		sel.Packages = append(sel.Packages, config.HostPackage{Name: name})
	}
	steps, err := Dnf{}.Steps(sel, c)
	if err != nil {
		t.Fatal(err)
	}
	return steps
}

func TestDnfPreview(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		hp := testDnfPackages()
		n := newPkgNode(t, shell, dnfNodeStubs)
		n.put("/db/next/jq", "1.6-21.el9\n")
		n.put("/db/installed/docker-ce", "3:28.0.0-1.el9\n")
		n.put("/db/held/jq", "1.6-21.el9\n")
		n.put(RepoDir+"/norca-old.repo", "")
		n.put(RPMKeyDir+"/norca-old.asc", "")
		n.check(dnfSteps(t, hp, Context{}),
			"run dnf repository docker",
			"delete "+RepoDir+"/norca-old.repo", "delete "+RPMKeyDir+"/norca-old.asc",
			"run package containerd.io 1.7.27-3.1.el9 is installed",
			"run package docker-ce 3:28.0.0-1.el9 becomes 3:27.3.1-1.el9",
			"run package jq is installed, version known after the repository is added",
			"run package containerd.io held", "run package jq released")

		// An installed package without a version stays as it is.
		n.put("/db/next/jq", "1.7-1.el9\n")
		n.put("/db/candidate/jq", "1.7-1.el9\n")
		n.put("/db/candidate/tree", "2.1.0-1.el9\n")
		n.put("/db/next/late", "1-1\n")
		hp.Dnf.Install = append(hp.Dnf.Install, config.HostPackage{Name: "tree"}, config.HostPackage{Name: "late"})
		n.check(dnfSteps(t, hp, Context{}),
			"run package tree 2.1.0-1.el9 is installed",
			"run package late is installed, version known after the indexes are read")
	})
}

func TestDnfPreview_Added(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newPkgNode(t, shell, dnfNodeStubs)
		n.put("/db/installed/qemu-kvm", "17:9.0-1.el9\n")
		n.put("/db/auto/qemu-kvm", "")
		n.put("/db/candidate/libvirt", "10.0-1.el9\n")
		n.check(dnfSteps(t, &config.HostPackages{Dnf: &config.DnfPackages{}},
			Context{Added: []string{"qemu-kvm", "libvirt"}, Candidates: []Candidate{{"libvirt", "CRB"}}}),
			"run package libvirt 10.0-1.el9 is installed",
			"update dnf packages marked user-installed: qemu-kvm")
	})
}

func TestDnfPreview_LocalFile(t *testing.T) {
	testLocalFilePreview(t, dnfNodeStubs, func(t *testing.T, p config.HostPackage) []step.Step {
		return dnfSteps(t, &config.HostPackages{Dnf: &config.DnfPackages{Install: []config.HostPackage{p}}}, Context{})
	})
}

// apkNodeStubs are apk on its two files and on those of db. An update gives the
// packages of next a candidate; an .apk file has its name and version as text.
var apkNodeStubs = map[string]string{
	"tar": `read -r name version <"$2" || exit 1
echo "pkgname = $name"; echo "pkgver = $version"`,
	"apk": `installed=/lib/apk/db/installed world=/etc/apk/world simulate=
if [ "$1" = --wait ]; then shift 2; fi
do=$1; shift
update() { for f in "$DB/next"/*; do if [ -f "$f" ]; then cp "$f" "$DB/candidate/"; fi; done; }
version() { awk -v p="P:$1" '$0 == p { f = 1; next } f && /^V:/ { print substr($0, 3); exit }' "$installed"; }
# install NAME VERSION ENTRY sets the version and the world entry.
install() {
  if [ "$(version "$1")" != "$2" ]; then
    awk -v p="P:$1" '$0 == p { f = 1 } !f { print } /^$/ { f = 0 }' "$installed" >"$DB/new"
    { cat "$DB/new"; echo "P:$1"; echo "V:$2"; echo; } >"$installed"
  fi
  awk -v n="$1" '{ e = $0; sub(/[=<>~].*/, "", e); sub(/@.*/, "", e) } e != n' "$world" >"$DB/new"
  { cat "$DB/new"; echo "$3"; } >"$world"
}
case $do in
update) update ;;
search) if [ -f "$DB/candidate/$2" ]; then echo "$2-$(cat "$DB/candidate/$2")"; fi ;;
info) for f in "$@"; do :; done; [ -f "$DB/owned/${f##*/}" ] ;;
add)
  for a in "$@"; do
    case $a in
    -s) simulate=1 ;;
    -U) update ;;
    -*) ;;
    *)
      if [ -n "$simulate" ]; then echo 'OK: 8 MiB in 18 packages'; exit 0; fi
      case $a in
      /*) read -r name v <"$a"; install "$name" "$v" "$name><Q1=" ;;
      *=*) name=${a%%=*}; install "${name%%@*}" "${a#*=}" "$a" ;;
      *) name=${a%%@*}; v=$(version "$name"); install "$name" "${v:-$(cat "$DB/candidate/$name")}" "$a" ;;
      esac ;;
    esac
  done ;;
esac`,
}

func apkSteps(t *testing.T, hp *config.HostPackages, c Context) []step.Step {
	t.Helper()
	c.Plan, c.Arch = &config.DeploymentPlan{HostPackages: hp}, "amd64"
	sel := SelectApk(hp.Apk, testNode, false)
	for _, name := range c.Added {
		sel.Packages = append(sel.Packages, config.HostPackage{Name: name})
	}
	steps, err := Apk{}.Steps(sel, c)
	if err != nil {
		t.Fatal(err)
	}
	return steps
}

func newApkNode(t *testing.T, shell []string) *pkgNode {
	t.Helper()
	n := newPkgNode(t, shell, apkNodeStubs)
	n.put("/lib/apk/db/installed", "P:containerd\nV:2.0-r0\n\nP:tree\nV:2.1-r0\n\nP:qemu-img\nV:9.0-r0\n\n")
	n.put("/etc/apk/world", "containerd\ntree=2.1-r0\n")
	return n
}

func TestApkPreview(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		hp := testApkPackages()
		n := newApkNode(t, shell)
		n.put("/db/next/jq", "1.7.1-r0\n")
		for _, key := range []string{"old.rsa.pub", "alpine.rsa.pub"} {
			n.put(ApkKeyDir+"/"+key, "key\n")
		}
		n.put("/db/owned/alpine.rsa.pub", "")
		n.put(ApkKeysRecord, "old.rsa.pub\nalpine.rsa.pub\ngone.rsa.pub\n")
		n.check(apkSteps(t, hp, Context{}),
			"run apk repositories",
			"delete "+ApkKeyDir+"/old.rsa.pub",
			"run package containerd 2.0-r0 becomes 1.7.27-r0",
			"run package norca-agent 0.3.0-r1 is installed",
			"run package jq is installed, version known after the repository is added",
			"run package tree: its entry in /etc/apk/world becomes tree")

		// jq is held at the version that it got; tree is held now.
		n.put("/db/candidate/jq", "1.8-r0\n")
		n.put("/db/candidate/less", "643-r0\n")
		n.put("/db/next/late", "1-r0\n")
		hp.Apk.Install[3].Hold = true
		hp.Apk.Install = append(hp.Apk.Install, config.HostPackage{Name: "less"}, config.HostPackage{Name: "late"})
		n.check(apkSteps(t, hp, Context{}),
			"run package tree: its entry in /etc/apk/world becomes tree=2.1-r0",
			"run package less 643-r0 is installed",
			"run package late is installed, version known after the indexes are read")

		// One more repository in the same file.
		hp.Apk.Repositories = append(hp.Apk.Repositories, config.ApkRepository{Name: "more", URL: "https://apk.example.com/more"})
		hp.Apk.Install = append(hp.Apk.Install, config.HostPackage{Name: "extra"})
		n.put("/db/candidate/extra", "1-r0\n")
		n.check(apkSteps(t, hp, Context{}),
			"update "+ApkRepositoriesFile, "run apk repositories",
			"run package extra is installed, version known after the repository is added")
	})
}

func TestApkPreview_Added(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newApkNode(t, shell)
		n.put("/db/candidate/libvirt", "11.3-r0\n")
		n.check(apkSteps(t, &config.HostPackages{Apk: &config.ApkPackages{}},
			Context{Added: []string{"qemu-img", "libvirt", "tree"}, Candidates: []Candidate{{"libvirt", "community"}}}),
			"run package libvirt 11.3-r0 is installed",
			"update apk world entries of the added packages: qemu-img")
	})
}

func TestApkPreview_LocalFile(t *testing.T) {
	stubs := map[string]string{"tar": apkNodeStubs["tar"],
		"apk": "mkdir -p /lib/apk/db /etc/apk; : >>/lib/apk/db/installed; : >>/etc/apk/world\n" + apkNodeStubs["apk"]}
	testLocalFilePreview(t, stubs, func(t *testing.T, p config.HostPackage) []step.Step {
		return apkSteps(t, &config.HostPackages{Apk: &config.ApkPackages{Install: []config.HostPackage{p}}}, Context{})
	})
}
