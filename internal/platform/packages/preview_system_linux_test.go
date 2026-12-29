// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package packages

import (
	"bytes"
	"crypto"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"github.com/ProtonMail/go-crypto/openpgp/packet"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The previews of the packages against the real package manager of this machine.
// Each case runs a preview, an apply and a preview again: the first must say
// what the apply then does, the last must be empty, and no preview may leave a
// trace. They change the system, so they run only in a test container, as root,
// with the variable of the package manager:
//
//	CGO_ENABLED=0 GOOS=linux go test -c -o packages.test ./internal/platform/packages
//	docker run --rm --init -v "$PWD:/w:ro" -e TMPDIR=/work debian:12 \
//	  sh -c 'mkdir /work; NORCA_TEST_APT=1 /w/packages.test -test.v -test.run OnThisSystem'
//
// NORCA_TEST_APT: Debian or Ubuntu. NORCA_TEST_DNF: a RHEL-like system or Fedora
// with rpm-build, rpm-sign, createrepo_c and gnupg2. NORCA_TEST_APK: Alpine with
// abuild. The repositories of the distribution must be reachable. TMPDIR is
// outside of the directories that are compared.

// sysNode is this machine.
type sysNode struct {
	// steps are those of the plan as it is now, packages its names.
	steps    func(t *testing.T) []step.Step
	packages func() []string
	// installed is the version of a package, "" without it.
	installed func(name string) string
	// writes are the files that the programs of a preview write, as they have no
	// option against it. Those of touches keep their content and get a new time.
	writes, touches *regexp.Regexp
}

// sysRoots are the directories whose files are compared by their content too.
var sysRoots = []string{"/var/cache", "/var/lib", "/var/log", "/etc", "/run", "/tmp", "/root", "/lib/apk", "/usr/lib/sysimage"}

// sysTree lists the files of this machine with everything that a write changes.
// The time of the inode is part of it: it shows also a file that was written and
// got its old time back.
func sysTree(t *testing.T) map[string]sysFile {
	t.Helper()
	skip := []string{"/proc", "/sys", "/dev", filepath.Clean(os.TempDir())}
	if tmp := filepath.Clean(os.TempDir()); tmp == "/tmp" {
		t.Fatal("TMPDIR must be outside of the directories that are compared")
	}
	tree := map[string]sysFile{}
	err := filepath.WalkDir("/", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if slices.Contains(skip, p) || p == "/w" || p == "/src" || p == "/go" {
			return fs.SkipDir
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("%s: no stat", p)
		}
		f := sysFile{what: fmt.Sprintf("%v uid %d size %d", info.Mode(), st.Uid, info.Size()),
			times: fmt.Sprintf("mtime %d.%09d ctime %d.%09d", st.Mtim.Sec, st.Mtim.Nsec, st.Ctim.Sec, st.Ctim.Nsec)}
		if info.Mode().IsRegular() && slices.ContainsFunc(sysRoots, func(r string) bool { return strings.HasPrefix(p, r+"/") }) {
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			f.what += fmt.Sprintf(" sha256 %x", sha256.Sum256(data))
		}
		tree[p] = f
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// sysFile is a file of a tree.
type sysFile struct{ what, times string }

// wrote compares two trees and fails the test for what a preview may not write.
func (n *sysNode) wrote(t *testing.T, before, after map[string]sysFile) {
	t.Helper()
	paths := slices.Collect(maps.Keys(before))
	for p := range after {
		if _, ok := before[p]; !ok {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	for _, p := range paths {
		b, a := before[p], after[p]
		switch {
		case a == b:
		case n.writes != nil && n.writes.MatchString(p):
			t.Logf("the preview writes %s, as expected", p)
		case n.touches != nil && n.touches.MatchString(p) && a.what == b.what:
			t.Logf("the preview gives %s a new time, as expected", p)
		default:
			t.Errorf("the preview writes %s\n    was %s\n    is  %s", p, b, a)
		}
	}
}

// preview returns the changes that a preview records, without what runs at each
// apply.
func (n *sysNode) preview(t *testing.T) []connector.NodeChange {
	t.Helper()
	steps := n.steps(t)
	before := sysTree(t)
	p := connector.Preview(connector.NewLocalConnector(t.Context()))
	var out strings.Builder
	if _, _, err := (&step.Executor{Conn: p, Host: "local", Out: &out}).RunAll(t.Context(), steps); err != nil {
		t.Fatalf("the preview: %v\n%s", err, out.String())
	}
	if s := out.String(); s != "" {
		t.Logf("the preview prints:\n%s", s)
	}
	n.wrote(t, before, sysTree(t))
	return slices.DeleteFunc(p.Changes(), func(c connector.NodeChange) bool { return c.EveryTime })
}

// sysLines are the changes as the tests compare them. New files and directories
// are left out: check looks for them itself.
func sysLines(changes []connector.NodeChange) []string {
	var res []string
	for _, c := range changes {
		if !c.Dir && c.Kind != connector.ChangeCreate {
			res = append(res, line(c))
		}
	}
	return res
}

var (
	sayBecomesRe   = regexp.MustCompile(`^package (\S+) (\S+) becomes (\S+)$`)
	sayInstalledRe = regexp.MustCompile(`^package (\S+) (\S+) is installed$`)
	// sayOpenRe are the lines that name no version.
	sayOpenRe = regexp.MustCompile(`^package (\S+) .*(version known after|is installed from the file|is installed if)`)
)

// apply runs the steps for real.
func (n *sysNode) apply(t *testing.T) string {
	t.Helper()
	var out strings.Builder
	if _, _, err := (&step.Executor{Conn: connector.NewLocalConnector(t.Context()), Host: "local", Out: &out}).RunAll(t.Context(), n.steps(t)); err != nil {
		t.Fatalf("the apply: %v\n%s", err, out.String())
	}
	return out.String()
}

// check runs a preview, which must say want, then an apply, which must do what
// the preview said, then a preview that is empty.
func (n *sysNode) check(t *testing.T, want ...string) {
	t.Helper()
	changes := n.preview(t)
	if got := sysLines(changes); !slices.Equal(got, want) {
		t.Errorf("the preview says:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	names := n.packages()
	before, files := map[string]string{}, n.ownFiles(t)
	for _, name := range names {
		before[name] = n.installed(name)
	}
	t.Logf("the apply prints:\n%s", n.apply(t))
	for _, name := range names {
		n.compare(t, changes, name, before[name], n.installed(name))
	}
	n.compareFiles(t, changes, files, n.ownFiles(t))
	var again []string
	for _, c := range n.preview(t) {
		again = append(again, line(c))
	}
	if len(again) > 0 {
		t.Errorf("a preview after the apply says:\n  %s", strings.Join(again, "\n  "))
	}
}

// compare looks for the lie: a version that is not the one of the preview, or a
// change that the preview did not name.
func (n *sysNode) compare(t *testing.T, changes []connector.NodeChange, name, before, after string) {
	t.Helper()
	said, open := "", false
	for _, c := range changes {
		if m := sayBecomesRe.FindStringSubmatch(c.What); m != nil && m[1] == name {
			said = m[3]
			if m[2] != before {
				t.Errorf("%s: the preview says that %s is installed, it is %q", name, m[2], before)
			}
		} else if m := sayInstalledRe.FindStringSubmatch(c.What); m != nil && m[1] == name {
			said = m[2]
			if before != "" {
				t.Errorf("%s: the preview says that it is installed, %s is there already", name, before)
			}
		} else if m := sayOpenRe.FindStringSubmatch(c.What); m != nil && m[1] == name {
			open = true
		}
	}
	switch {
	case said != "" && said != after:
		t.Errorf("%s: the preview says that it becomes %s, the apply made it %q", name, said, after)
	case said == "" && !open && before != after:
		t.Errorf("%s: the apply took it from %q to %q, and the preview says nothing", name, before, after)
	}
}

// ownFiles are the files that only the deployer writes, with their content.
func (n *sysNode) ownFiles(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, dir := range []string{SourcesDir, KeyringsDir, PreferencesDir, AuthDir, DebDir, RepoDir, RPMKeyDir, RPMDir, ApkKeyDir, apkRepositoriesDir, ApkDir} {
		found, err := filepath.Glob(dir + "/*")
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range found {
			info, err := os.Lstat(f)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().IsRegular() {
				files[f] = fmt.Sprintf("%v %x", info.Mode(), sha256.Sum256([]byte(readFile(t, f))))
			}
		}
	}
	return files
}

// compareFiles compares the files that an apply changed with the preview.
func (n *sysNode) compareFiles(t *testing.T, changes []connector.NodeChange, before, after map[string]string) {
	t.Helper()
	said := map[string]connector.ChangeKind{}
	for _, c := range changes {
		if strings.HasPrefix(c.What, "/") && !c.Dir {
			said[c.What] = c.Kind
		}
	}
	for f, a := range after {
		if b, ok := before[f]; !ok && said[f] != connector.ChangeCreate {
			t.Errorf("the apply made %s, the preview says %q", f, said[f])
		} else if ok && b != a && said[f] != connector.ChangeUpdate && said[f] != connector.ChangeMode {
			t.Errorf("the apply changed %s, the preview says %q", f, said[f])
		}
	}
	for f := range before {
		if _, ok := after[f]; !ok && said[f] != connector.ChangeDelete {
			t.Errorf("the apply deleted %s, the preview says %q", f, said[f])
		}
	}
	for f, kind := range said {
		_, there := after[f]
		if there == (kind == connector.ChangeDelete) || before[f] == after[f] {
			t.Errorf("the preview says %s %s, the apply did not", kind, f)
		}
	}
}

// run runs a command of the test itself.
func run(t *testing.T, script string, env ...string) string {
	t.Helper()
	c := exec.Command("sh", "-euc", script)
	c.Env = append(os.Environ(), env...)
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", script, err, out)
	}
	return strings.TrimSpace(string(out))
}

// serveRepositories serves a directory over HTTP on the loopback. The answers
// have no time: a test changes a repository twice in a second.
func serveRepositories(t *testing.T, dir string) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	files := http.FileServer(http.Dir(dir))
	s := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del("If-Modified-Since")
		files.ServeHTTP(w, r)
	})}
	go func() { _ = s.Serve(l) }()
	t.Cleanup(func() { _ = s.Close() })
	return "http://" + l.Addr().String()
}

// put writes a file of the test.
func put(t *testing.T, path string, data []byte) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// aptRepo is a flat repository of apt that a test changes: its packages are
// built and its index is signed here.
type aptRepo struct {
	dir    string
	key    *openpgp.Entity
	origin string
	debs   map[string][]byte // by file name
	index  map[string]string // the entry of the index, by file name
}

func newAptRepo(t *testing.T, dir, origin string) (r *aptRepo, publicKey string) {
	t.Helper()
	key, err := openpgp.NewEntity("Norca test "+origin, "", origin+"@example.org", &packet.Config{Algorithm: packet.PubKeyAlgoRSA, RSABits: 3072, DefaultHash: crypto.SHA256})
	if err != nil {
		t.Fatal(err)
	}
	var pub bytes.Buffer
	w, err := armor.Encode(&pub, openpgp.PublicKeyType, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(key.Serialize(w), w.Close()); err != nil {
		t.Fatal(err)
	}
	return &aptRepo{dir: dir, key: key, origin: origin, debs: map[string][]byte{}, index: map[string]string{}}, pub.String() + "\n"
}

// add puts a package into the repository.
func (r *aptRepo) add(t *testing.T, name, version string, fields ...string) {
	t.Helper()
	file := name + "_" + version + "_all.deb"
	deb := buildDeb(t, name, version, fields...)
	r.debs[file] = deb
	r.index[file] = debControl(name, version, fields...) +
		fmt.Sprintf("Filename: ./%s\nSize: %d\nSHA256: %x\nDescription: test package\n", file, len(deb), sha256.Sum256(deb))
	r.write(t)
}

func (r *aptRepo) write(t *testing.T) {
	t.Helper()
	var packages strings.Builder
	for _, file := range slices.Sorted(maps.Keys(r.index)) {
		put(t, filepath.Join(r.dir, file), r.debs[file])
		packages.WriteString(r.index[file] + "\n")
	}
	put(t, filepath.Join(r.dir, "Packages"), []byte(packages.String()))
	release := fmt.Sprintf("Origin: %s\nLabel: %[1]s\nSuite: stable\nDate: %s\nSHA256:\n %x %d Packages\n", r.origin,
		time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05 UTC"), sha256.Sum256([]byte(packages.String())), packages.Len())
	var signed bytes.Buffer
	w, err := clearsign.Encode(&signed, r.key.PrivateKey, &packet.Config{DefaultHash: crypto.SHA256})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, release); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(r.dir, "InRelease"), signed.Bytes())
}

// withoutDistribution takes the repositories of the distribution away, so that a
// case loads the indexes of the test only.
func withoutDistribution(t *testing.T, files ...string) {
	t.Helper()
	for _, f := range files {
		if _, err := os.Stat(f); err != nil {
			continue
		}
		data := readFile(t, f)
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { put(t, f, []byte(data)) })
	}
}

func TestAptPreviewOnThisSystem(t *testing.T) {
	if os.Getenv("NORCA_TEST_APT") != "1" {
		t.Skip("NORCA_TEST_APT is not set (a Debian container as root)")
	}
	dir := t.TempDir()
	url := serveRepositories(t, filepath.Join(dir, "www"))
	repoA, keyA := newAptRepo(t, filepath.Join(dir, "www", "a"), "TestA")
	repoB, keyB := newAptRepo(t, filepath.Join(dir, "www", "b"), "TestB")
	repoA.add(t, "norca-one", "1.0-1")
	repoA.add(t, "norca-two", "1.0-1", "Depends: norca-three")
	repoA.add(t, "norca-three", "1.0-1")
	a := config.AptRepository{Name: "a", URI: url + "/a", Suite: "./", Key: keyA}
	b := config.AptRepository{Name: "b", URI: url + "/b", Suite: "./", Key: keyB}

	hp := &config.HostPackages{Apt: &config.AptPackages{}}
	var c Context
	names := func() []string {
		res := slices.Clone(c.Added)
		for _, p := range hp.Apt.Install {
			res = append(res, p.Name)
		}
		return res
	}
	n := &sysNode{packages: names,
		steps: func(t *testing.T) []step.Step { t.Helper(); return aptSteps(t, hp, c) },
		installed: func(name string) string {
			out, _ := exec.Command("sh", "-c", `dpkg-query -W -f='${Status} ${Version}\n' `+name+` 2>/dev/null | awk '$3 == "installed" { print $4 }'`).Output()
			return strings.TrimSpace(string(out))
		}}
	update := func(t *testing.T) { t.Helper(); run(t, "apt-get -qq update") }
	on, off := true, false
	const indexes, added, changed, removed = "version known after the indexes are read", "version known after the repository is added",
		"version known after the repository is changed", "version known after a repository is removed"

	// The images of Docker have settings that no node has: they turn the caches of
	// apt off and delete what it downloaded.
	run(t, "rm -f /etc/apt/apt.conf.d/docker-*")
	t.Run("a node without an index", func(t *testing.T) {
		run(t, "rm -rf /var/lib/apt/lists/* /var/cache/apt/*.bin")
		hp.Apt.Install = []config.HostPackage{{Name: "ed"}, {Name: "gzip"}}
		n.check(t, "run package ed is installed, "+indexes,
			"run package gzip "+n.installed("gzip")+" may change, "+indexes+" [depends on: the indexes are read]")
	})
	withoutDistribution(t, "/etc/apt/sources.list", "/etc/apt/sources.list.d/debian.sources", "/etc/apt/sources.list.d/ubuntu.sources")
	t.Run("a new repository", func(t *testing.T) {
		hp.Apt.Repositories = []config.AptRepository{a}
		hp.Apt.Install = []config.HostPackage{{Name: "norca-one"}}
		n.check(t, "run package norca-one is installed, "+added)
	})
	t.Run("a new package of a known repository", func(t *testing.T) {
		hp.Apt.Install = append(hp.Apt.Install, config.HostPackage{Name: "norca-two", Hold: true})
		n.check(t, "run package norca-two 1.0-1 is installed", "run package norca-two held")
	})
	t.Run("a newer version", func(t *testing.T) {
		repoA.add(t, "norca-one", "2.0-1")
		repoA.add(t, "norca-two", "2.0-1", "Depends: norca-three")
		update(t)
		n.check(t, "run package norca-one 1.0-1 becomes 2.0-1") // norca-two is held
	})
	t.Run("a version of a held package", func(t *testing.T) {
		hp.Apt.Install[1].Version = "2.0-1"
		n.check(t, "run package norca-two 1.0-1 becomes 2.0-1")
	})
	t.Run("an older version", func(t *testing.T) {
		hp.Apt.Install[0].Version, hp.Apt.Install[0].Hold = "1.0-1", true
		n.check(t, "run package norca-one 2.0-1 becomes 1.0-1", "run package norca-one held")
	})
	t.Run("released", func(t *testing.T) {
		hp.Apt.Install[0].Version, hp.Apt.Install[0].Hold = "", false
		n.check(t, "run package norca-one 1.0-1 becomes 2.0-1", "run package norca-one released")
	})
	t.Run("a package that came as a dependency, and optional ones", func(t *testing.T) {
		repoA.add(t, "norca-maybe", "1.0-1")
		update(t)
		c.Added = []string{"norca-three", "norca-maybe", "norca-never"}
		c.Optional = []string{"norca-maybe", "norca-never"}
		n.check(t, "run package norca-maybe 1.0-1 is installed", "update apt packages marked manual: norca-three")
		c = Context{}
	})
	t.Run("without update_cache", func(t *testing.T) {
		hp.UpdateCache = &off
		n.check(t, "run apt repository a") // its index is read once
		repoA.add(t, "norca-one", "3.0-1")
		repoA.add(t, "norca-four", "1.0-1")
		update(t)
		n.check(t) // no package is missing
		hp.Apt.Install = append(hp.Apt.Install, config.HostPackage{Name: "norca-four"})
		n.check(t, "run package norca-one 2.0-1 becomes 3.0-1", "run package norca-four 1.0-1 is installed")
	})
	t.Run("a second repository without update_cache", func(t *testing.T) {
		repoB.add(t, "norca-one", "4.0-1")
		repoB.add(t, "norca-five", "1.0-1")
		hp.Apt.Repositories = append(hp.Apt.Repositories, b)
		n.check(t, "run apt repository b")
		hp.Apt.Install = append(hp.Apt.Install, config.HostPackage{Name: "norca-five"})
		n.check(t, "run package norca-one 3.0-1 becomes 4.0-1", "run package norca-five 1.0-1 is installed")
	})
	hp.UpdateCache = &on
	t.Run("a pinned repository", func(t *testing.T) {
		// With a priority over 1000 apt goes down to the version of the
		// repository.
		hp.Apt.Install = hp.Apt.Install[:1]
		hp.Apt.Repositories[0].PinPriority, hp.Apt.Repositories[0].PinRelease = 1001, "o=TestA"
		n.check(t, "run package norca-one 4.0-1 may change, "+changed+" [depends on: the repository is changed]")
		hp.Apt.Repositories[0].PinPriority = 200
		n.check(t, "update "+PreferencesPath(&a), "run package norca-one 3.0-1 may change, "+changed+" [depends on: the repository is changed]")
		if v := n.installed("norca-one"); v != "4.0-1" {
			t.Errorf("installed %s", v)
		}
	})
	t.Run("a dropped repository", func(t *testing.T) {
		hp.Apt.Repositories = hp.Apt.Repositories[:1]
		n.check(t, "delete "+SourcePath(&b), "delete "+KeyringPath(&b, true),
			"run package norca-one 4.0-1 may change, "+removed+" [depends on: a repository is removed]")
	})
	t.Run("a local file", func(t *testing.T) {
		file := put(t, filepath.Join(dir, "norca-file_1.0-1_amd64.deb"), buildDeb(t, "norca-file", "1.0-1"))
		hp.Apt.Install = []config.HostPackage{{Name: "norca-file", File: file}}
		n.check(t, "run package norca-file is installed from the file norca-file_1.0-1_amd64.deb")
		file = put(t, filepath.Join(dir, "norca-file_2.0-1_amd64.deb"), buildDeb(t, "norca-file", "2.0-1"))
		hp.Apt.Install[0].File = file
		n.check(t, "run package norca-file 1.0-1 may change, version known after the file norca-file_2.0-1_amd64.deb is copied"+
			" [depends on: the file norca-file_2.0-1_amd64.deb is copied]")
		file = put(t, filepath.Join(dir, "norca-file_3.0-1_amd64.deb"), buildDeb(t, "norca-file", "3.0-1"))
		hp.Apt.Install[0] = config.HostPackage{Name: "norca-file", File: file, Version: "3.0-1", Hold: true}
		n.check(t, "run package norca-file 2.0-1 becomes 3.0-1", "run package norca-file held")
	})
	t.Run("an empty plan", func(t *testing.T) {
		hp.Apt.Install, hp.Apt.Repositories = nil, nil
		n.check(t, "delete "+SourcePath(&a), "delete "+KeyringPath(&a, true), "delete "+PreferencesPath(&a))
	})
}

// dnfRepo is a repository of dnf that a test changes. Its packages are signed.
type dnfRepo struct{ dir, build string }

// newDnfKey makes the key that signs the packages, in $GNUPGHOME.
func newDnfKey(t *testing.T, dir string) (publicKey string) {
	t.Helper()
	home := filepath.Join(dir, "gpg")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GNUPGHOME", home)
	t.Cleanup(func() { _ = exec.Command("gpgconf", "--homedir", home, "--kill", "all").Run() })
	run(t, "gpg --batch --quiet --passphrase '' --quick-gen-key 'Norca test <rpm@example.org>' rsa3072 sign never")
	return run(t, "gpg --armor --export rpm@example.org") + "\n"
}

// add puts a package into the repository.
func (r *dnfRepo) add(t *testing.T, name, version string, fields ...string) {
	t.Helper()
	rpm := buildRPM(t, r.build, name, version, "1", fields...)
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, `rpmsign --define '_gpg_name rpm@example.org' --addsign "$RPM" >/dev/null 2>&1; cp "$RPM" "$REPO"; createrepo_c -q "$REPO"`, "RPM="+rpm, "REPO="+r.dir)
}

func TestDnfPreviewOnThisSystem(t *testing.T) {
	if os.Getenv("NORCA_TEST_DNF") != "1" {
		t.Skip("NORCA_TEST_DNF is not set (a RHEL-like container as root)")
	}
	for _, tool := range []string{"rpmbuild", "rpmsign", "createrepo_c", "gpg"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s", tool)
		}
	}
	dir := t.TempDir()
	url := serveRepositories(t, filepath.Join(dir, "www"))
	key := newDnfKey(t, dir)
	repoA := &dnfRepo{dir: filepath.Join(dir, "www", "a"), build: filepath.Join(dir)}
	repoB := &dnfRepo{dir: filepath.Join(dir, "www", "b"), build: filepath.Join(dir)}
	repoA.add(t, "norca-one", "1.0")
	repoA.add(t, "norca-two", "1.0", "Epoch: 1", "Requires: norca-three")
	repoA.add(t, "norca-three", "1.0")
	a := config.DnfRepository{Name: "a", BaseURL: url + "/a", Key: key}
	b := config.DnfRepository{Name: "b", BaseURL: url + "/b", Key: key}

	hp := &config.HostPackages{Dnf: &config.DnfPackages{}}
	var c Context
	n := &sysNode{
		// What dnf and rpm write also when they only read: dnf has no option that
		// turns its logs off (dnf5 starts a new file at 1 MiB). rpm, and dnf 4 for
		// the reason of a package, open their database with the shared memory of
		// SQLite. dnf 4 puts its lock file into the cache, adds what it computed
		// to the .solv files there, and notes in a cache without metadata that no
		// repository is expired. Both give files of the metadata a new time of the
		// inode when they read them.
		writes: regexp.MustCompile(`^/var/log/(dnf\.log|dnf\.librepo\.log|dnf\.rpm\.log|hawkey\.log|dnf5\.log)(\.1)?$` +
			`|^/var/lib/dnf/history\.sqlite-shm$|^/var/cache/dnf/([^/]*\.solvx?|expired_repos\.json)$`),
		touches: regexp.MustCompile(`^(/var/log|(/var/lib|/usr/lib/sysimage)/rpm(/rpmdb\.sqlite-(shm|wal))?` +
			`|/var/lib/dnf(/history\.sqlite(-wal)?)?|/var/cache/dnf(/.*)?|/var/cache/libdnf5/.*)$`),
		packages: func() []string {
			res := slices.Clone(c.Added)
			for _, p := range hp.Dnf.Install {
				res = append(res, p.Name)
			}
			return res
		},
		steps: func(t *testing.T) []step.Step { t.Helper(); return dnfSteps(t, hp, c) },
		installed: func(name string) string {
			out, _ := exec.Command("rpm", "-q", "--qf", `%{EPOCHNUM}:%{VERSION}-%{RELEASE}`, name).Output()
			if v, ok := strings.CutPrefix(string(out), "0:"); ok || strings.Contains(v, ":") {
				return v
			}
			return ""
		}}
	update := func(t *testing.T) { t.Helper(); run(t, "dnf -q --refresh makecache >/dev/null") }
	on, off := true, false
	const indexes, added, changed, removed = "version known after the indexes are read", "version known after the repository is added",
		"version known after the repository is changed", "version known after a repository is removed"

	// dnf 4 has the command in a package of its own.
	versionlock := run(t, "if dnf -C -q --disablerepo='*' versionlock list >/dev/null 2>&1; then echo there; fi")
	t.Run("a node without an index", func(t *testing.T) {
		run(t, "rm -rf /var/cache/dnf/* /var/cache/libdnf5/*")
		hp.Dnf.Install = []config.HostPackage{{Name: "tree"}, {Name: "gzip"}}
		n.check(t, "run package tree is installed, "+indexes)
	})
	t.Run("a new repository and a held package", func(t *testing.T) {
		hp.Dnf.Repositories = []config.DnfRepository{a}
		hp.Dnf.Install = []config.HostPackage{{Name: "norca-one", Hold: true}}
		want := []string{"run dnf repository a", "run package norca-one is installed, " + added, "run package norca-one held"}
		if versionlock == "" {
			want = slices.Insert(want, 2, "run dnf versionlock")
		}
		n.check(t, want...)
	})
	distribution, err := filepath.Glob(RepoDir + "/*.repo")
	if err != nil {
		t.Fatal(err)
	}
	withoutDistribution(t, slices.DeleteFunc(distribution, func(f string) bool { return f == RepoFilePath(&a) })...)
	t.Run("a new package of a known repository", func(t *testing.T) {
		hp.Dnf.Install = append(hp.Dnf.Install, config.HostPackage{Name: "norca-two"})
		n.check(t, "run package norca-two 1:1.0-1 is installed")
	})
	t.Run("a newer version", func(t *testing.T) {
		repoA.add(t, "norca-one", "2.0")
		repoA.add(t, "norca-two", "2.0", "Epoch: 1", "Requires: norca-three")
		update(t)
		n.check(t) // dnf install upgrades nothing
	})
	t.Run("a version of a held package", func(t *testing.T) {
		hp.Dnf.Install[0].Version = "2.0-1"
		n.check(t, "run package norca-one 1.0-1 becomes 2.0-1")
	})
	t.Run("a version with an epoch", func(t *testing.T) {
		hp.Dnf.Install[1].Version = "1:2.0-1"
		n.check(t, "run package norca-two 1:1.0-1 becomes 1:2.0-1")
	})
	t.Run("an older version", func(t *testing.T) {
		hp.Dnf.Install[0].Version, hp.Dnf.Install[1] = "1.0-1", config.HostPackage{Name: "norca-two", Version: "1:1.0-1", Hold: true}
		n.check(t, "run package norca-one 2.0-1 becomes 1.0-1", "run package norca-two 1:2.0-1 becomes 1:1.0-1", "run package norca-two held")
	})
	t.Run("released", func(t *testing.T) {
		hp.Dnf.Install[0].Version, hp.Dnf.Install[0].Hold = "", false
		n.check(t, "run package norca-one released")
	})
	t.Run("a package that came as a dependency", func(t *testing.T) {
		repoA.add(t, "norca-maybe", "1.0")
		update(t)
		c.Added = []string{"norca-three", "norca-maybe"}
		n.check(t, "run package norca-maybe 1.0-1 is installed", "update dnf packages marked user-installed: norca-three")
		c = Context{}
	})
	t.Run("without update_cache", func(t *testing.T) {
		hp.UpdateCache = &off
		n.check(t)
		hp.Dnf.Install = append(hp.Dnf.Install, config.HostPackage{Name: "norca-three"})
		repoA.add(t, "norca-four", "1.0")
		update(t)
		hp.Dnf.Install = append(hp.Dnf.Install, config.HostPackage{Name: "norca-four"})
		n.check(t, "run package norca-four 1.0-1 is installed")
		hp.UpdateCache = &on
	})
	t.Run("a second repository", func(t *testing.T) {
		repoB.add(t, "norca-one", "4.0")
		repoB.add(t, "norca-five", "1.0")
		hp.Dnf.Repositories = append(hp.Dnf.Repositories, b)
		hp.Dnf.Install = append(hp.Dnf.Install, config.HostPackage{Name: "norca-five"})
		n.check(t, "run dnf repository b", "run package norca-five is installed, "+added)
	})
	t.Run("a repository with a priority", func(t *testing.T) {
		repoA.add(t, "norca-six", "1.0")
		repoB.add(t, "norca-six", "2.0")
		repoB.add(t, "norca-seven", "1.0")
		update(t)
		hp.Dnf.Repositories[0].Priority = 10
		hp.Dnf.Install = append(hp.Dnf.Install, config.HostPackage{Name: "norca-seven"})
		n.check(t, "update "+RepoFilePath(&a), "run dnf repository a", "run package norca-seven is installed, "+changed)
		// dnf takes the package of the repository with the lower number, also
		// when another one has a newer version.
		hp.Dnf.Install = append(hp.Dnf.Install, config.HostPackage{Name: "norca-six"})
		n.check(t, "run package norca-six 1.0-1 is installed")
	})
	t.Run("a dropped repository", func(t *testing.T) {
		repoA.add(t, "norca-eight", "1.0")
		update(t)
		hp.Dnf.Repositories = hp.Dnf.Repositories[:1]
		hp.Dnf.Install = append(hp.Dnf.Install, config.HostPackage{Name: "norca-eight"})
		n.check(t, "delete "+RepoFilePath(&b), "delete "+RPMKeyPath(&b), "run package norca-eight is installed, "+removed)
	})
	t.Run("a local file", func(t *testing.T) {
		build := filepath.Join(dir, "files")
		if err := os.MkdirAll(build, 0o755); err != nil {
			t.Fatal(err)
		}
		hp.Dnf.Install = []config.HostPackage{{Name: "norca-file", File: buildRPM(t, build, "norca-file", "1.0", "1")}}
		n.check(t, "run package norca-file is installed from the file norca-file-1.0-1.noarch.rpm")
		hp.Dnf.Install[0].File = buildRPM(t, build, "norca-file", "2.0", "1")
		n.check(t, "run package norca-file 1.0-1 may change, version known after the file norca-file-2.0-1.noarch.rpm is copied"+
			" [depends on: the file norca-file-2.0-1.noarch.rpm is copied]")
		hp.Dnf.Install[0] = config.HostPackage{Name: "norca-file", File: buildRPM(t, build, "norca-file", "3.0", "1"), Version: "3.0-1", Hold: true}
		n.check(t, "run package norca-file 2.0-1 becomes 3.0-1", "run package norca-file held")
	})
	t.Run("an empty plan", func(t *testing.T) {
		hp.Dnf.Install, hp.Dnf.Repositories = nil, nil
		n.check(t, "delete "+RepoFilePath(&a), "delete "+RPMKeyPath(&a))
	})
}

// apkRepos are repositories of apk that a test changes, built and signed by
// abuild with a key of their own.
type apkRepos struct{ dir, key string }

func newApkRepos(t *testing.T, dir string) *apkRepos {
	t.Helper()
	r := &apkRepos{dir: dir}
	run(t, `HOME=$DIR/home PACKAGER="Norca test <repo@example.org>" abuild-keygen -a -n >/dev/null 2>&1`, "DIR="+dir)
	r.key = run(t, `find "$DIR/home" -name '*.rsa.pub'`, "DIR="+dir)
	return r
}

// add puts a package into the repository www/<repo>/test. abuild reads the index
// again with the keys of the system, so the key is there meanwhile.
func (r *apkRepos) add(t *testing.T, repo, name, version, depends string) {
	t.Helper()
	run(t, `trusted="/etc/apk/keys/${KEY##*/}" had=
if [ -e "$trusted" ]; then had=1; fi
cp "$KEY" /etc/apk/keys/
mkdir -p "$DIR/$REPO/test/$NAME"; cd "$DIR/$REPO/test/$NAME"
cat >APKBUILD <<EOS
pkgname=$NAME
pkgver=$VERSION
pkgrel=0
pkgdesc="a package of the tests of norca-deployer"
url="https://example.org"
arch="noarch"
license="MIT"
options="!check"
depends="$DEPENDS"
package() {
  mkdir -p "\$pkgdir/usr/share/$NAME"
  echo "$VERSION" >"\$pkgdir/usr/share/$NAME/version"
}
EOS
export HOME="$DIR/home" PACKAGER="Norca test <repo@example.org>" REPODEST="$DIR/www/$REPO"
{ abuild -F rootpkg && abuild -F index; } >"$DIR/abuild.log" 2>&1 || { cat "$DIR/abuild.log"; exit 1; }
[ -n "$had" ] || rm -f "$trusted"`, "KEY="+r.key, "DIR="+r.dir, "REPO="+repo, "NAME="+name, "VERSION="+version, "DEPENDS="+depends)
}

func TestApkPreviewOnThisSystem(t *testing.T) {
	if os.Getenv("NORCA_TEST_APK") != "1" {
		t.Skip("NORCA_TEST_APK is not set (an Alpine container as root)")
	}
	if _, err := exec.LookPath("abuild"); err != nil {
		t.Skip("no abuild (apk add abuild)")
	}
	dir := t.TempDir()
	url := serveRepositories(t, filepath.Join(dir, "www"))
	repos := newApkRepos(t, dir)
	repos.add(t, "a", "norca-one", "1.0", "")
	repos.add(t, "a", "norca-two", "1.0", "norca-three")
	repos.add(t, "a", "norca-three", "1.0", "")
	keyFile := ApkKeyDir + "/" + filepath.Base(repos.key)
	a := config.ApkRepository{Name: "a", URL: url + "/a/test", KeyFile: repos.key}
	b := config.ApkRepository{Name: "b", URL: url + "/b/test", KeyFile: repos.key}
	tagged := config.ApkRepository{Name: "tagged", URL: url + "/tagged/test", KeyFile: repos.key, Tagged: true}

	hp := &config.HostPackages{Apk: &config.ApkPackages{}}
	var c Context
	n := &sysNode{
		packages: func() []string {
			res := slices.Clone(c.Added)
			for _, p := range hp.Apk.Install {
				res = append(res, p.Name)
			}
			return res
		},
		steps: func(t *testing.T) []step.Step { t.Helper(); return apkSteps(t, hp, c) },
		installed: func(name string) string {
			out, _ := exec.Command("sh", "-c", "awk -v p='P:"+name+"' '$0 == p { f = 1; next } f && /^V:/ { print substr($0, 3); exit }' /lib/apk/db/installed").Output()
			return strings.TrimSpace(string(out))
		}}
	update := func(t *testing.T) { t.Helper(); run(t, "apk update >/dev/null") }
	on, off := true, false
	const indexes, added, removed = "version known after the indexes are read", "version known after the repository is added",
		"version known after a repository is removed"
	entry := func(name, entry string) string {
		return "run package " + name + ": its entry in /etc/apk/world becomes " + entry
	}

	t.Run("a node without an index", func(t *testing.T) {
		run(t, "apk del -q tree 2>/dev/null || true; rm -rf /var/cache/apk/*") // another test may have installed it
		hp.Apk.Install = []config.HostPackage{{Name: "tree"}, {Name: "busybox"}}
		n.check(t, "run package tree is installed, "+indexes)
	})
	withoutDistribution(t, "/etc/apk/repositories")
	t.Run("a new repository", func(t *testing.T) {
		hp.Apk.Repositories = []config.ApkRepository{a}
		hp.Apk.Install = []config.HostPackage{{Name: "norca-one"}}
		n.check(t, "run apk repositories", "run package norca-one is installed, "+added)
	})
	t.Run("a new package of a known repository", func(t *testing.T) {
		hp.Apk.Install = append(hp.Apk.Install, config.HostPackage{Name: "norca-two", Hold: true})
		n.check(t, "run package norca-two 1.0-r0 is installed")
	})
	t.Run("a newer version", func(t *testing.T) {
		repos.add(t, "a", "norca-one", "2.0", "")
		repos.add(t, "a", "norca-two", "2.0", "norca-three")
		update(t)
		n.check(t) // apk add upgrades nothing
	})
	t.Run("a version of a held package", func(t *testing.T) {
		hp.Apk.Install[1].Version = "2.0-r0"
		n.check(t, "run package norca-two 1.0-r0 becomes 2.0-r0")
	})
	t.Run("a newer version and a missing package", func(t *testing.T) {
		repos.add(t, "a", "norca-four", "1.0", "")
		update(t)
		hp.Apk.Install = append(hp.Apk.Install, config.HostPackage{Name: "norca-four"})
		n.check(t, "run package norca-four 1.0-r0 is installed")
	})
	t.Run("an older version", func(t *testing.T) {
		hp.Apk.Install[1].Version = "1.0-r0"
		n.check(t, "run package norca-two 2.0-r0 becomes 1.0-r0")
	})
	t.Run("held and released", func(t *testing.T) {
		hp.Apk.Install[0].Hold = true
		hp.Apk.Install[1] = config.HostPackage{Name: "norca-two"}
		n.check(t, entry("norca-one", "norca-one=1.0-r0"), entry("norca-two", "norca-two"))
	})
	t.Run("a package that came as a dependency", func(t *testing.T) {
		repos.add(t, "a", "norca-maybe", "1.0", "")
		update(t)
		c.Added = []string{"norca-three", "norca-maybe"}
		n.check(t, "run package norca-maybe 1.0-r0 is installed", "update apk world entries of the added packages: norca-three")
		c = Context{}
	})
	t.Run("without update_cache", func(t *testing.T) {
		hp.UpdateCache = &off
		n.check(t)
		repos.add(t, "a", "norca-five", "1.0", "")
		update(t)
		hp.Apk.Install = append(hp.Apk.Install, config.HostPackage{Name: "norca-five"})
		n.check(t, "run package norca-five 1.0-r0 is installed")
	})
	t.Run("a second repository without update_cache", func(t *testing.T) {
		repos.add(t, "b", "norca-six", "1.0", "")
		hp.Apk.Repositories = append(hp.Apk.Repositories, b)
		hp.Apk.Install = append(hp.Apk.Install, config.HostPackage{Name: "norca-six"})
		n.check(t, "update "+ApkRepositoriesFile, "run apk repositories", "run package norca-six is installed, "+added)
		hp.UpdateCache = &on
	})
	t.Run("a tagged repository", func(t *testing.T) {
		repos.add(t, "a", "norca-seven", "1.0", "")
		repos.add(t, "a", "norca-eight", "2.0", "")
		repos.add(t, "tagged", "norca-seven", "2.0", "")
		repos.add(t, "tagged", "norca-eight", "1.0", "")
		// The order of the versions is not that of their texts, nor of the index.
		repos.add(t, "a", "norca-ten", "10.0", "")
		repos.add(t, "b", "norca-ten", "9.0", "")
		hp.Apk.Repositories = append(hp.Apk.Repositories, tagged)
		n.check(t, "update "+ApkRepositoriesFile, "run apk repositories")
		// Only a package that names the repository comes from it.
		hp.Apk.Install = append(hp.Apk.Install, config.HostPackage{Name: "norca-seven"}, config.HostPackage{Name: "norca-eight", Repository: "tagged"},
			config.HostPackage{Name: "norca-ten"})
		n.check(t, "run package norca-seven 1.0-r0 is installed", "run package norca-eight 1.0-r0 is installed", "run package norca-ten 10.0-r0 is installed")
	})
	t.Run("a dropped repository", func(t *testing.T) {
		repos.add(t, "a", "norca-nine", "1.0", "")
		update(t)
		hp.Apk.Repositories = slices.Delete(hp.Apk.Repositories, 1, 2)
		hp.Apk.Install = append(hp.Apk.Install, config.HostPackage{Name: "norca-nine"})
		n.check(t, "update "+ApkRepositoriesFile, "run apk repositories", "run package norca-nine is installed, "+removed)
	})
	t.Run("a local file", func(t *testing.T) {
		file := func(version string) string {
			repos.add(t, "files", "norca-file", version, "")
			return run(t, `find "$DIR/www/files" -name "norca-file-$VERSION-r0.apk"`, "DIR="+dir, "VERSION="+version)
		}
		hp.Apk.Install = []config.HostPackage{{Name: "norca-file", File: file("1.0")}, {Name: "norca-eight", Repository: "tagged"}}
		n.check(t, "run package norca-file is installed from the file norca-file-1.0-r0.apk")
		hp.Apk.Install[0].File = file("2.0")
		n.check(t, "run package norca-file 1.0-r0 may change, version known after the file norca-file-2.0-r0.apk is copied"+
			" [depends on: the file norca-file-2.0-r0.apk is copied]")
		hp.Apk.Install[0].File, hp.Apk.Install[0].Version = file("3.0"), "3.0-r0"
		n.check(t, "run package norca-file 2.0-r0 becomes 3.0-r0")
	})
	t.Run("an empty plan", func(t *testing.T) {
		run(t, "apk del -q norca-eight")
		hp.Apk.Install, hp.Apk.Repositories = nil, nil
		n.check(t, "delete "+ApkRepositoriesFile, "delete "+keyFile)
	})
}
