// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package packages

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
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
	n.fix = strings.NewReplacer("/etc/", posix+"/etc/", "/var/lib/norca-deployer", posix+"/deployer", "/lib/apk/", posix+"/lib/apk/",
		"/var/lib/apt/", posix+"/apt/")
	bodies := map[string]string{}
	for name, body := range stubs {
		bodies[name] = "DB='" + posix + "/db'\n" + n.fix.Replace(body)
	}
	n.bin = shelltest.Commands(t, bodies)
	for _, d := range []string{"etc", "deployer", "apt/lists", "db/installed", "db/candidate", "db/next", "db/held", "db/auto"} {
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
	} else if rest, ok := strings.CutPrefix(path, "/var/lib/apt"); ok {
		path = "/apt" + rest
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

// changes runs the steps over a preview, which must leave the node as it is,
// and returns every change that it recorded.
func (n *pkgNode) changes(steps []step.Step) []connector.NodeChange {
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
	return p.Changes()
}

// line is a change as the tests compare it.
func line(c connector.NodeChange) string {
	s := string(c.Kind) + " " + c.What
	if c.DependsOn != "" {
		s += " [depends on: " + c.DependsOn + "]"
	}
	return s
}

// preview returns the changes of the commands, and of the files that the node
// has. checkAll compares the others too.
func (n *pkgNode) preview(steps []step.Step) []string {
	n.t.Helper()
	var res []string
	for _, c := range n.changes(steps) {
		if !c.EveryTime && !c.Dir && c.Kind != connector.ChangeCreate {
			res = append(res, line(c))
		}
	}
	return res
}

// checkAll compares everything that a preview records, also what is new and
// what runs every time.
func (n *pkgNode) checkAll(steps []step.Step, want ...string) {
	n.t.Helper()
	var got []string
	for _, c := range n.changes(steps) {
		s := line(c)
		if c.Dir {
			s = "dir " + s
		}
		if c.EveryTime {
			s = "every time " + s
		}
		if c.AfterMode != 0 {
			s += fmt.Sprintf(" %#o", c.AfterMode)
		}
		got = append(got, s)
	}
	if !slices.Equal(got, want) {
		n.t.Errorf("the preview records:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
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

// aptCache is the begin of the stubs that open the cache of apt: they write it
// unless both of its files are switched off.
const aptCache = `case " $* " in
*' -o Dir::Cache::pkgcache= -o Dir::Cache::srcpkgcache= '*) ;;
*) echo x >>"$DB/pkgcache" ;;
esac
`

// aptStubs are apt and dpkg on the files of db. An update gives the packages
// of next a candidate; a .deb file has its name and version as text.
var aptStubs = map[string]string{
	"dpkg-query": `for name in "$@"; do :; done
if [ -f "$DB/installed/$name" ]; then echo "install ok installed $(cat "$DB/installed/$name")"; fi`,
	"dpkg-deb": `read -r name version <"$2" || exit 1
case $3 in Package) echo "$name" ;; *) echo "$version" ;; esac`,
	"apt-cache": aptCache + `if [ -f "$DB/candidate/$2" ]; then echo "$2:"; echo "  Candidate: $(cat "$DB/candidate/$2")"; fi`,
	"apt-mark": aptCache + `do=$1; shift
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
  : >/var/lib/apt/lists/example_InRelease
  : >/var/lib/apt/lists/example_main_binary-amd64_Packages.lz4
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
			"run package libvirt0 is installed, version known after the indexes are read",
			"run package lock is installed if the repositories have it [depends on: the indexes are read]",
			"update apt packages marked manual: qemu")

		// The indexes are there: a package without a candidate stays away.
		n.put("/db/next/libvirt0", "10.1\n")
		n.put("/db/candidate/swtpm", "0.7\n")
		n.check(aptSteps(t, &config.HostPackages{Apt: &config.AptPackages{}},
			Context{Added: []string{"qemu", "swtpm", "lock"}, Optional: []string{"lock"}}),
			"run package swtpm 0.7 is installed")

		// A new repository can have it.
		n.put("/db/next/lock", "9\n")
		hp := &config.HostPackages{Apt: &config.AptPackages{Repositories: testHostPackages().Apt.Repositories}}
		out := n.check(aptSteps(t, hp, Context{Added: []string{"lock"}, Optional: []string{"lock"}}),
			"run package lock is installed if the repositories have it [depends on: the repository is added]")
		if !strings.Contains(out, "package lock 9") {
			t.Errorf("the apply did not install it:\n%s", out)
		}
	})
}

// The candidates are those of the repositories before the run. When the run
// adds or changes one, they say nothing about the version that apply installs,
// and an installed package can get another one.
func TestAptPreview_RepositoriesChange(t *testing.T) {
	const mayChange = "run package jq %s may change, version known after the repository is %s [depends on: the repository is %[2]s]"
	shelltest.Each(t, func(t *testing.T, shell []string) {
		hp := testHostPackages()
		hp.Apt.Install = []config.HostPackage{{Name: "jq"}, {Name: "curl"}}
		n := newPkgNode(t, shell, aptStubs)
		n.put("/var/lib/apt/lists/debian_Packages", "")
		for _, name := range []string{"jq", "curl"} {
			n.put("/db/installed/"+name, "1.6\n")
			n.put("/db/candidate/"+name, "1.6\n")
		}
		n.put("/db/next/jq", "1.7-1\n")
		out := n.check(aptSteps(t, hp, Context{}), fmt.Sprintf(mayChange, "1.6", "added"),
			"run package curl 1.6 may change, version known after the repository is added [depends on: the repository is added]")
		if !strings.Contains(out, "package jq 1.7-1") {
			t.Errorf("the apply did not upgrade it:\n%s", out)
		}

		repo := &hp.Apt.Repositories[0]
		hp.Apt.Install = append(hp.Apt.Install[:1], config.HostPackage{Name: "tree"})
		n.put("/db/candidate/tree", "2.1\n")
		version := "1.7-1"
		change := func(next string, want ...string) {
			t.Helper()
			n.put("/db/next/jq", next+"\n")
			n.check(aptSteps(t, hp, Context{}), append(want, fmt.Sprintf(mayChange, version, "changed"),
				"run package tree 2.1 may change, version known after the repository is changed [depends on: the repository is changed]")...)
			version = next
		}
		repo.Suite = "other"
		n.put("/db/next/jq", "1.8\n")
		n.check(aptSteps(t, hp, Context{}), "update "+SourcePath(repo), fmt.Sprintf(mayChange, version, "changed"),
			"run package tree is installed, version known after the repository is changed")
		version = "1.8"
		repo.PinPriority = 900
		change("1.9") // the pin is a new file
		repo.PinPriority = 500
		change("2.0", "update "+PreferencesPath(repo))
		repo.PinPriority = 0
		change("2.1", "delete "+PreferencesPath(repo))

		// Without update_cache nothing is installed while no package is missing, so
		// an installed one stays as it is.
		off := false
		hp.UpdateCache = &off
		n.check(aptSteps(t, hp, Context{}), "run apt repository internal")
		repo.Suite = "third"
		n.put("/db/next/jq", "3.0\n")
		n.check(aptSteps(t, hp, Context{}), "update "+SourcePath(repo), "run apt repository internal")
	})
}

// A repository that the plan drops takes its versions and its pin along: a pin
// can have held a package back, and a candidate can be gone.
func TestAptPreview_RepositoryDropped(t *testing.T) {
	const mayChange = "run package jq 1.6 may change, version known after a repository is removed [depends on: a repository is removed]"
	for name, tt := range map[string]struct {
		file, candidate, next, want string
	}{
		"its pin held the package back":       {PreferencesDir + "/norca-old.pref", "1.6", "1.7", "package jq 1.7"},
		"it alone had the version offered":    {SourcesDir + "/norca-old.sources", "9", "1.6", "package jq 1.6"},
		"only its login and its key are left": {AuthDir + "/norca-old.conf", "1.6", "1.6", "package jq 1.6"},
	} {
		t.Run(name, func(t *testing.T) {
			shelltest.Each(t, func(t *testing.T, shell []string) {
				n := newPkgNode(t, shell, aptStubs)
				n.put("/var/lib/apt/lists/debian_Packages", "")
				n.put(tt.file, "")
				n.put("/db/installed/jq", "1.6\n")
				n.put("/db/candidate/jq", tt.candidate+"\n")
				n.put("/db/next/jq", tt.next+"\n")
				want := []string{"delete " + tt.file}
				if !strings.HasPrefix(tt.file, AuthDir) {
					want = append(want, mayChange)
				}
				hp := &config.HostPackages{Apt: &config.AptPackages{Install: []config.HostPackage{{Name: "jq"}}}}
				if out := n.check(aptSteps(t, hp, Context{}), want...); !strings.Contains(out, tt.want+"\n") {
					t.Errorf("not %q in the apply:\n%s", tt.want, out)
				}
			})
		})
	}
}

// Without update_cache one missing package makes apt install all of the plan,
// which takes an installed one without a version to its candidate.
func TestAptPreview_InstalledAlongWithAMissing(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		off := false
		hp := &config.HostPackages{UpdateCache: &off, Apt: &config.AptPackages{}}
		n := newPkgNode(t, shell, aptStubs)
		n.put("/var/lib/apt/lists/debian_Packages", "")
		for _, p := range []string{"jq", "curl"} {
			n.put("/db/installed/"+p, "1.6\n")
			n.put("/db/candidate/"+p, "1.6\n")
		}
		n.put("/db/candidate/jq", "1.7\n") // the lists have a newer one already
		n.put("/db/candidate/tree", "2.1\n")
		hp.Apt.Install = []config.HostPackage{{Name: "jq"}, {Name: "curl"}}
		n.check(aptSteps(t, hp, Context{})) // none is missing

		hp.Apt.Install = append(hp.Apt.Install, config.HostPackage{Name: "tree"})
		n.check(aptSteps(t, hp, Context{}), "run package jq 1.6 becomes 1.7", "run package tree 2.1 is installed")

		// Another version of one of them counts too.
		n.put("/db/candidate/jq", "1.8\n")
		hp.Apt.Install[2].Version = "2.0"
		n.check(aptSteps(t, hp, Context{}), "run package jq 1.7 becomes 1.8", "run package tree 2.1 becomes 2.0")

		// So do a package of the libvirt block, and an optional one that a
		// repository has.
		n.put("/db/candidate/jq", "1.9\n")
		n.check(aptSteps(t, hp, Context{Added: []string{"swtpm"}, Optional: []string{"swtpm"}}))
		n.put("/db/candidate/swtpm", "0.7\n")
		n.check(aptSteps(t, hp, Context{Added: []string{"swtpm"}, Optional: []string{"swtpm"}}),
			"run package jq 1.8 becomes 1.9", "run package swtpm 0.7 is installed")

		// A new repository, whose indexes are read when its files are there.
		hp.Apt.Repositories = testHostPackages().Apt.Repositories
		n.put("/db/next/jq", "2.0\n")
		n.put("/db/next/less", "643\n")
		hp.Apt.Install = append(hp.Apt.Install, config.HostPackage{Name: "less"})
		const added = "version known after the repository is added"
		n.check(aptSteps(t, hp, Context{}), "run apt repository internal",
			"run package jq 1.9 may change, "+added+" [depends on: the repository is added]",
			"run package curl 1.6 may change, "+added+" [depends on: the repository is added]",
			"run package less is installed, "+added)

		// The indexes were not read after the last change of the files.
		if err := os.Remove(n.disk(AptIndexDir + "/internal")); err != nil {
			t.Fatal(err)
		}
		n.put("/db/next/jq", "2.1\n")
		n.put("/db/next/nano", "8\n")
		hp.Apt.Install = append(hp.Apt.Install, config.HostPackage{Name: "nano"})
		const read = "version known after the indexes are read"
		n.check(aptSteps(t, hp, Context{}), "run apt repository internal",
			"run package jq 2.0 may change, "+read+" [depends on: the indexes are read]",
			"run package curl 1.6 may change, "+read+" [depends on: the indexes are read]",
			"run package less 643 may change, "+read+" [depends on: the indexes are read]",
			"run package nano is installed, "+read)

		// Only the copied file tells whether its package is another one.
		n.put("/db/candidate/jq", "2.2\n")
		file := localFile(t, "one", "1.0")
		n.put("/db/installed/one", "0.9\n")
		hp.Apt.Install = append(hp.Apt.Install, config.HostPackage{Name: "one", File: file})
		const copied = "may change, version known after the file one.pkg is copied [depends on: the file one.pkg is copied]"
		n.check(aptSteps(t, hp, Context{}), "run package jq 2.1 "+copied, "run package one 0.9 "+copied)
	})
}

// With pipefail a pipe fails when its reader ends before the writer. What only a
// preview runs has no such reader.
func TestPreviews_ReadAllOfAPipe(t *testing.T) {
	early := regexp.MustCompile(`\|\s*(head|grep( -\w+)* -\w*q|sed [^|]*q[;}]|awk [^|]*\bexit\b)`)
	for name, steps := range map[string][]step.Step{
		"apt": aptSteps(t, testHostPackages(), Context{Added: []string{"swtpm"}, Optional: []string{"swtpm"}}),
		"dnf": dnfSteps(t, testDnfPackages(), Context{Added: []string{"swtpm"}}),
		"apk": apkSteps(t, testApkPackages(), Context{Added: []string{"swtpm"}}),
	} {
		apply := map[string]bool{}
		for i := range steps {
			for line := range strings.SplitSeq(step.ApplyCommand(&steps[i])+"\n"+step.CheckCommand(&steps[i]), "\n") {
				apply[line] = true
			}
		}
		for i := range steps {
			if steps[i].Preview == "" {
				continue
			}
			for line := range strings.SplitSeq(step.PreviewCommand(&steps[i]), "\n") {
				if !apply[line] && early.MatchString(line) {
					t.Errorf("%s: %s", name, line)
				}
			}
		}
	}
}

// A node that never read an index knows no version yet.
func TestAptPreview_NoIndexes(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newPkgNode(t, shell, aptStubs)
		n.put("/db/installed/jq", "1.6\n")
		n.put("/db/candidate/jq", "1.6\n")
		n.put("/db/next/jq", "1.7\n")
		n.check(aptSteps(t, &config.HostPackages{Apt: &config.AptPackages{Install: []config.HostPackage{{Name: "jq"}}}}, Context{}),
			"run package jq 1.6 may change, version known after the indexes are read [depends on: the indexes are read]")
	})
}

// Everything that the preview of a new repository records.
func TestAptPreview_All(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		hp := testHostPackages()
		n := newPkgNode(t, shell, aptStubs)
		n.checkAll(aptSteps(t, hp, Context{}),
			"dir create /etc/apt/keyrings 0755",
			"create /etc/apt/keyrings/norca-internal.asc 0644",
			"create /etc/apt/sources.list.d/norca-internal.sources 0644",
			"run package norca-redis 8.0.2-1norca1 is installed",
			"run package jq is installed, version known after the repository is added",
			"run package norca-redis held",
			"every time run apt versions")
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
		if err := os.RemoveAll(n.disk("/var/lib/norca-deployer")); err != nil {
			t.Fatal(err)
		}
		// Without a version in the plan only the file can tell.
		const unless = "run package one 1.0 may change, version known after the file one.pkg is copied [depends on: the file one.pkg is copied]"
		n.check(steps(t, config.HostPackage{Name: "one", File: file}), unless)

		// Another content under the same name.
		if err := os.WriteFile(file, []byte("one 2.0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		n.check(steps(t, config.HostPackage{Name: "one", File: file}), "update "+n.fileDir(steps(t, config.HostPackage{Name: "one", File: file}))+"/one.pkg", unless)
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
// the packages of next a candidate. An install upgrades an installed package that
// it names, as dnf 4 does; dnf5 does not. A repoquery does not look at the
// priorities of the repositories: newest is what it finds in place of the
// candidate. Without -C every query writes the list of the expired repositories.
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
[ -n "$cached" ] || echo x >>"$DB/expired_repos"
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
  if [ -f "$DB/newest/$name" ]; then cat "$DB/newest/$name"; elif [ -f "$DB/candidate/$name" ]; then cat "$DB/candidate/$name"; fi ;;
list)
  [ "$1" = --available ] && [ -f "$DB/candidate/$2" ] || { echo 'Error: No matching Packages to list' >&2; exit 1; }
  echo 'Available Packages'
  echo "$2-libs.x86_64   0-1   other"
  echo "$2.noarch   $(cat "$DB/candidate/$2")   main" ;;
install | downgrade)
  update
  for p in "$@"; do
    case $p in
    /*) read -r name version <"$p"; echo "0:$version" >"$DB/installed/$name"; continue ;;
    esac
    if [ -f "$DB/candidate/$p" ]; then
      echo "0:$(cat "$DB/candidate/$p")" >"$DB/installed/$p"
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

		// An installed package without a version stays as it is, also when
		// others are missing. A repository with a lower priority has a newer tree.
		n.put("/db/newest/tree", "3.0-1.el9\n")
		n.put("/db/next/jq", "1.7-1.el9\n")
		n.put("/db/candidate/jq", "1.7-1.el9\n")
		n.put("/db/candidate/tree", "2.1.0-1.el9\n")
		n.put("/db/next/late", "1-1\n")
		hp.Dnf.Install = append(hp.Dnf.Install, config.HostPackage{Name: "tree"}, config.HostPackage{Name: "late"})
		out := n.check(dnfSteps(t, hp, Context{}),
			"run package tree 2.1.0-1.el9 is installed",
			"run package late is installed, version known after the indexes are read")
		if !strings.Contains(out, "package jq 1.6-21.el9\n") {
			t.Errorf("the apply changed the version of jq:\n%s", out)
		}
	})
}

// A changed file of a repository: its metadata are not those that the node has.
// Another password is no change of the repository.
func TestDnfPreview_RepositoryChanges(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		hp := &config.HostPackages{Dnf: &config.DnfPackages{Repositories: []config.DnfRepository{{
			Name: "docker", BaseURL: "https://rpm.example.com/9", Key: testDnfPackages().Dnf.Repositories[0].Key,
			Auth: &config.RepositoryAuth{Username: "reader", Password: "one"},
		}}}}
		n := newPkgNode(t, shell, dnfNodeStubs)
		n.check(dnfSteps(t, hp, Context{}), "run dnf repository docker (with credentials)")
		n.put("/db/candidate/tree", "2.1.0-1.el9\n")
		n.put("/db/next/tree", "2.1.0-1.el9\n")
		hp.Dnf.Install = []config.HostPackage{{Name: "tree"}}
		file := RepoFilePath(&hp.Dnf.Repositories[0])
		hp.Dnf.Repositories[0].Auth.Password = "two"
		if got, want := n.preview(dnfSteps(t, hp, Context{})), []string{"update " + file, "run dnf repository docker (with credentials)",
			"run package tree 2.1.0-1.el9 is installed"}; !slices.Equal(got, want) {
			t.Errorf("another password: %q", got)
		}
		hp.Dnf.Repositories[0].BaseURL = "https://rpm.example.com/10"
		n.check(dnfSteps(t, hp, Context{}), "update "+file, "run dnf repository docker (with credentials)",
			"run package tree is installed, version known after the repository is changed")

		// A dropped one: what it offers is gone.
		hp.Dnf.Repositories = nil
		hp.Dnf.Install = append(hp.Dnf.Install, config.HostPackage{Name: "less"})
		n.put("/db/candidate/less", "643-1.el9\n")
		n.check(dnfSteps(t, hp, Context{}), "delete "+file, "delete "+RPMKeyDir+"/norca-docker.asc",
			"run package less is installed, version known after a repository is removed")
	})
}

func TestDnfPreview_All(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newPkgNode(t, shell, dnfNodeStubs)
		n.checkAll(dnfSteps(t, testDnfPackages(), Context{}),
			"dir create /etc/pki/rpm-gpg 0755",
			"dir create /etc/yum.repos.d 0755",
			"dir create /var/lib/norca-deployer/dnf-index 0700",
			"create /etc/pki/rpm-gpg/norca-docker.asc 0644",
			"create /etc/yum.repos.d/norca-docker.repo 0644",
			"run dnf repository docker",
			"run package containerd.io 1.7.27-3.1.el9 is installed",
			"run package docker-ce 3:27.3.1-1.el9 is installed",
			"run package jq is installed, version known after the repository is added",
			"run package containerd.io held",
			"every time run dnf versions")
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
search)
  case " $* " in *' --no-network '*) ;; *) echo x >>"$DB/indexes" ;; esac
  for name in "$@"; do :; done
  if [ -f "$DB/candidate/$name" ]; then echo "$name-$(cat "$DB/candidate/$name")"; fi ;;
policy)
  case " $* " in *' --no-network '*) ;; *) echo x >>"$DB/indexes" ;; esac
  for name in "$@"; do :; done
  if [ -f "$DB/candidate/$name" ] || [ -n "$(version "$name")" ]; then echo "$name policy:"; fi
  if [ -n "$(version "$name")" ]; then echo "  $(version "$name"):"; echo '    lib/apk/db/installed'; fi
  if [ -f "$DB/candidate/$name" ]; then
    printf '  0.1-r0:\n    https://apk.example.com/old\n  %s:\n    https://apk.example.com/main\n' "$(cat "$DB/candidate/$name")"
  fi
  for f in "$DB/candidate/$name"@*; do
    if [ -f "$f" ]; then printf '  %s:\n    @%s https://apk.example.com/x\n' "$(cat "$f")" "${f#*@}"; fi
  done ;;
info) for f in "$@"; do :; done; [ -f "$DB/owned/${f##*/}" ] ;;
add)
  case " $* " in *' --no-network '*) ;; *) echo x >>"$DB/indexes" ;; esac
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
      *)
        name=${a%%@*}; v=$(version "$name"); c=$DB/candidate/$name
        if [ -f "$DB/candidate/$a" ]; then c=$DB/candidate/$a; fi
        install "$name" "${v:-$(cat "$c")}" "$a" ;;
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
		// A tagged repository is there only for the packages that name it.
		n.put("/db/candidate/less@norca-mine", "700-r0\n")
		n.put("/db/candidate/nmap", "8-r0\n")
		n.put("/db/candidate/nmap@norca-mine", "7-r0\n")
		n.put("/db/candidate/curl", "8.9-r0\n")
		hp.Apk.Install = append(hp.Apk.Install, config.HostPackage{Name: "nmap", Repository: "mine"}, config.HostPackage{Name: "curl", Repository: "mine"})
		n.check(apkSteps(t, hp, Context{}),
			"run package tree: its entry in /etc/apk/world becomes tree=2.1-r0",
			"run package less 643-r0 is installed",
			"run package late is installed, version known after the indexes are read",
			"run package nmap 7-r0 is installed",
			"run package curl 8.9-r0 is installed")

		// One more repository in the same file.
		hp.Apk.Repositories = append(hp.Apk.Repositories, config.ApkRepository{Name: "more", URL: "https://apk.example.com/more"})
		hp.Apk.Install = append(hp.Apk.Install, config.HostPackage{Name: "extra"})
		n.put("/db/candidate/extra", "1-r0\n")
		n.check(apkSteps(t, hp, Context{}),
			"update "+ApkRepositoriesFile, "run apk repositories",
			"run package extra is installed, version known after the repository is added")

		// One less, then none.
		n.put("/db/candidate/nano", "8-r0\n")
		n.put("/db/candidate/file", "5-r0\n")
		hp.Apk.Repositories = hp.Apk.Repositories[:len(hp.Apk.Repositories)-1]
		hp.Apk.Install = append(hp.Apk.Install, config.HostPackage{Name: "nano"})
		n.check(apkSteps(t, hp, Context{}), "update "+ApkRepositoriesFile, "run apk repositories",
			"run package nano is installed, version known after a repository is removed")
		n.put("/etc/apk/world", "containerd\n") // no package of a tagged repository
		hp.Apk.Repositories = nil
		hp.Apk.Install = []config.HostPackage{{Name: "file"}}
		n.check(apkSteps(t, hp, Context{}), "delete "+ApkRepositoriesFile, "delete "+ApkKeyDir+"/packager-6b0763be.rsa.pub",
			"run package file is installed, version known after a repository is removed")
	})
}

func TestApkPreview_All(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newApkNode(t, shell)
		n.checkAll(apkSteps(t, testApkPackages(), Context{}),
			"dir create /etc/apk/keys 0755",
			"dir create /etc/apk/repositories.d 0755",
			"dir create /var/lib/norca-deployer/apk-index 0700",
			"create /etc/apk/keys/packager-6b0763be.rsa.pub 0644",
			"create /etc/apk/repositories.d/norca.list 0644",
			"run apk repositories",
			"run package containerd 2.0-r0 becomes 1.7.27-r0",
			"run package norca-agent 0.3.0-r1 is installed",
			"run package jq is installed, version known after the repository is added",
			"run package tree: its entry in /etc/apk/world becomes tree",
			"every time run apk versions")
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
