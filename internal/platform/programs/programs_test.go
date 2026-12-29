// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package programs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/programs/programstest"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
)

// host is a fake node that gets programs.
type host struct {
	*connector.FakeConnector
	node *programstest.Node
	spec Spec
	dir  string // of the program files on the deployer machine
	// copies are the uploads that were made.
	copies []string
	// fail is a program whose upload is cut.
	fail string
}

func newHost(t *testing.T, windows bool) *host {
	t.Helper()
	h := &host{FakeConnector: connector.NewFakeConnector(), dir: t.TempDir()}
	h.node = programstest.New(windows, h.Files)
	h.Handler = h.node.Execute
	h.spec = Spec{Host: "10.0.0.1", Windows: windows, Dir: "/opt/norca/programs", Others: []string{"/opt/norca/apps"}, Out: io.Discard}
	if windows {
		h.spec.Dir, h.spec.Others = `C:\norca-programs`, []string{`C:\norca\apps`}
	}
	return h
}

func (h *host) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	h.copies = append(h.copies, dest)
	if err := h.FakeConnector.CopyFile(src, dest, mode); err != nil {
		return err
	}
	if h.fail != "" && strings.Contains(dest, h.fail) {
		return errors.New("the connection is lost")
	}
	return nil
}

// want sets the programs of the plan: pairs of a name and a content.
func (h *host) want(t *testing.T, programs ...string) {
	t.Helper()
	h.spec.Programs = nil
	for i := 0; i < len(programs); i += 2 {
		h.spec.Programs = append(h.spec.Programs, programFile(t, h.dir, programs[i], programs[i+1]))
	}
}

func programFile(t *testing.T, dir, name, content string) Program {
	t.Helper()
	sum := sha256.Sum256([]byte(content))
	p := Program{Name: name, Path: filepath.Join(dir, name), SHA256: hex.EncodeToString(sum[:])}
	if err := os.WriteFile(p.Path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// sync runs Sync and returns the changed programs and the uploads.
func (h *host) sync(t *testing.T) (changed, uploads []string) {
	t.Helper()
	planned, _ := h.preview(t)
	h.copies = nil
	changed, err := Sync(t.Context(), h, h.spec)
	if err != nil {
		t.Fatal(err)
	}
	// Only the deletion shows that a program still runs.
	if len(h.node.Running) == 0 && !slices.Equal(planned, changed) {
		t.Errorf("the preview says %q, and %q changed", planned, changed)
	}
	for _, c := range h.copies {
		if !strings.Contains(c, "programs.json") {
			uploads = append(uploads, c)
		}
	}
	return changed, uploads
}

// preview runs Sync over a preview, which must change nothing on the node, and
// returns the changed programs and the changes as "kind path". Every sync of
// the tests compares itself with it.
func (h *host) preview(t *testing.T) (changed, changes []string) {
	t.Helper()
	begin, calls, commands := h.spec.Begin, h.node.Calls, h.Commands
	h.spec.Begin = func() error { t.Error("Begin of a preview"); return nil }
	h.copies, h.node.Calls = nil, nil
	before := map[string]string{}
	for p, c := range h.Files {
		before[p] = string(c)
	}
	p := connector.Preview(h)
	changed, err := Sync(t.Context(), p, h.spec)
	if err != nil {
		t.Fatal(err)
	}
	h.unchanged(t, before)
	for _, c := range h.node.Calls {
		switch name, _, _ := strings.Cut(c, " "); name {
		case "real_dir", "system_dirs", "dir_state", "dir_names", "file_state", "check_record":
		default:
			t.Errorf("the preview called %s", c)
		}
	}
	if len(h.copies) > 0 {
		t.Errorf("the preview wrote %q", h.copies)
	}
	h.spec.Begin, h.node.Calls, h.Commands = begin, calls, commands
	for _, c := range p.Changes() {
		changes = append(changes, string(c.Kind)+" "+c.What)
	}
	return changed, changes
}

// refused runs Sync, which must fail with the text, and checks that no file
// of the node changed.
func (h *host) refused(t *testing.T, want string) {
	t.Helper()
	before := map[string]string{}
	for p, c := range h.Files {
		before[p] = string(c)
	}
	_, err := Sync(t.Context(), h, h.spec)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want an error with %q", err, want)
	}
	h.unchanged(t, before)
}

func (h *host) unchanged(t *testing.T, before map[string]string) {
	t.Helper()
	for p, c := range h.Files {
		if old, ok := before[p]; !ok || old != string(c) {
			t.Errorf("%s was written", p)
		}
		delete(before, p)
	}
	for p := range before {
		t.Errorf("%s was deleted", p)
	}
}

func both(t *testing.T, fn func(t *testing.T, windows bool)) {
	t.Run("linux", func(t *testing.T) { fn(t, false) })
	t.Run("windows", func(t *testing.T) { fn(t, true) })
}

// path is a program or another file in a directory of the node.
func (h *host) path(name string) string {
	if h.spec.Windows {
		return h.spec.Dir + `\` + name + ".exe"
	}
	return h.spec.Dir + "/" + name
}

func (h *host) record() string { return (&node{windows: h.spec.Windows}).recordPath() }

func TestSync(t *testing.T) {
	both(t, func(t *testing.T, windows bool) {
		h := newHost(t, windows)
		begun := 0
		h.spec.Begin = func() error {
			if len(h.Files) != 0 && begun == 0 {
				t.Error("the node was changed before Begin")
			}
			begun++
			return nil
		}
		h.want(t, "one", "1", "two", "2")
		if changed, uploads := h.sync(t); !slices.Equal(changed, []string{"one", "two"}) || len(uploads) != 2 || begun != 1 {
			t.Fatalf("first run: changed %v, uploads %v, begun %d", changed, uploads, begun)
		}
		if string(h.Files[h.path("one")]) != "1" || string(h.Files[h.path("two")]) != "2" || h.Files[h.record()] == nil {
			t.Fatalf("the files are %v", h.Files)
		}
		if changed, _ := h.sync(t); len(changed) != 0 || len(h.copies) != 0 || begun != 1 {
			t.Fatalf("second run: changed %v, copies %v, begun %d", changed, h.copies, begun)
		}

		// A new version, a program less, and one with rights that were changed.
		h.want(t, "one", "1a", "three", "3")
		if changed, uploads := h.sync(t); !slices.Equal(changed, []string{"one", "three", "two"}) || len(uploads) != 2 {
			t.Fatalf("update: changed %v, uploads %v", changed, uploads)
		}
		if h.Files[h.path("two")] != nil || string(h.Files[h.path("one")]) != "1a" {
			t.Fatalf("the files are %v", h.Files)
		}
		h.node.Rights[h.path("one")] = false
		if changed, _ := h.sync(t); !slices.Equal(changed, []string{"one"}) {
			t.Fatalf("other rights: changed %v", changed)
		}

		// Without programs the files, the directory and the record go.
		h.want(t)
		if changed, _ := h.sync(t); !slices.Equal(changed, []string{"one", "three"}) || len(h.Files) != 0 || len(h.node.Dirs) != 0 {
			t.Fatalf("removal: changed %v, files %v, directories %v", changed, h.Files, h.node.Dirs)
		}
		before := len(h.Commands)
		h.sync(t)
		if len(h.Commands) != before {
			t.Fatalf("a node without programs costs commands: %q", h.Commands[before:])
		}
	})
}

// A preview names each file and directory that the sync and the removal then
// make, write and delete. The directory of the programs goes when the deployer
// made it and nothing stays in it.
func TestSync_Preview(t *testing.T) {
	both(t, func(t *testing.T, windows bool) {
		h := newHost(t, windows)
		want := func(changes ...string) {
			t.Helper()
			if _, got := h.preview(t); !slices.Equal(got, changes) {
				t.Errorf("changes %q, want %q", got, changes)
			}
		}
		h.want(t, "one", "1", "two", "2")
		want("create "+h.spec.Dir, "create "+h.path("one"), "create "+h.path("two"))
		h.sync(t)
		want()
		h.want(t, "one", "1b", "three", "3")
		want("update "+h.path("one"), "create "+h.path("three"), "delete "+h.path("two"))
		h.sync(t)
		want()

		removal := func(changes ...string) {
			t.Helper()
			files, dirs := len(h.Files), len(h.node.Dirs)
			p := connector.Preview(h)
			if err := Remove(t.Context(), p, windows); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, c := range p.Changes() {
				got = append(got, string(c.Kind)+" "+c.What)
			}
			if !slices.Equal(got, changes) || len(h.Files) != files || len(h.node.Dirs) != dirs {
				t.Errorf("the removal: %q, want %q, files %d", got, changes, len(h.Files))
			}
		}
		// What a cut upload left goes with the program.
		h.Files[(&node{windows: windows}).join(entry{Name: "one", Dir: h.spec.Dir}, uploadSuffix)] = []byte("cut")
		removal("delete "+h.path("one"), "delete "+h.path("three"), "delete "+h.spec.Dir)
		none := h.spec
		h.want(t)
		want("delete "+h.path("one"), "delete "+h.path("three"), "delete "+h.spec.Dir)
		// A file of somebody else keeps the directory.
		h.Files[h.path("mine")] = []byte("mine")
		want("delete "+h.path("one"), "delete "+h.path("three"))
		removal("delete "+h.path("one"), "delete "+h.path("three"))
		delete(h.Files, h.path("mine"))

		// Another programs_dir: the old one goes.
		h.spec = none
		old := h.spec.Dir
		first, third := h.path("one"), h.path("three")
		h.spec.Dir = map[bool]string{false: "/srv/programs", true: `D:\programs`}[windows]
		want("create "+h.spec.Dir, "create "+h.path("one"), "create "+h.path("three"), "delete "+first, "delete "+third, "delete "+old)
		h.sync(t)
		if h.node.Dirs[old] || !h.node.Dirs[h.spec.Dir] {
			t.Errorf("directories %v", h.node.Dirs)
		}
	})
}

// A directory that the deployer did not make stays.
func TestSync_PreviewOfAForeignDirectory(t *testing.T) {
	both(t, func(t *testing.T, windows bool) {
		h := newHost(t, windows)
		h.node.Dirs[h.spec.Dir] = true
		h.want(t, "one", "1")
		h.sync(t)
		h.want(t)
		if _, got := h.preview(t); !slices.Equal(got, []string{"delete " + h.path("one")}) {
			t.Errorf("changes %q", got)
		}
	})
}

// The names of a directory in each shell, also hidden ones.
func TestDirNames(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		root := t.TempDir()
		names := func(dir string) string {
			t.Helper()
			out, err := shelltest.Run(t, shell, "", "set -eu\n"+posixFunctions+"dir_names "+connector.ShellQuote(shelltest.Path(root)+dir)+"\n")
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			return out
		}
		if err := os.Mkdir(filepath.Join(root, "empty"), 0o750); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"one", ".two.norca-new", "..x", "a b"} {
			if err := os.WriteFile(filepath.Join(root, name), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got := names("/none"); got != "" {
			t.Errorf("no directory: %q", got)
		}
		if got := names("/empty"); got != "dir there\n" {
			t.Errorf("empty: %q", got)
		}
		got := answers(names(""), "name")
		slices.Sort(got)
		if want := []string{"..x", ".two.norca-new", "a b", "empty", "one"}; !slices.Equal(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})
}

// A new programs_dir takes the programs along.
func TestSync_OtherDirectory(t *testing.T) {
	both(t, func(t *testing.T, windows bool) {
		h := newHost(t, windows)
		h.want(t, "one", "1")
		h.sync(t)
		first := h.path("one")
		h.spec.Dir = map[bool]string{false: "/srv/programs", true: `D:\programs`}[windows]
		if changed, _ := h.sync(t); !slices.Contains(changed, "one") {
			t.Fatalf("changed %v", changed)
		}
		if h.Files[first] != nil || string(h.Files[h.path("one")]) != "1" || len(h.node.Dirs) != 1 {
			t.Fatalf("files %v, directories %v", h.Files, h.node.Dirs)
		}
		if changed, _ := h.sync(t); len(changed) != 0 {
			t.Fatalf("again: changed %v", changed)
		}
	})
}

func TestSync_ForeignFile(t *testing.T) {
	both(t, func(t *testing.T, windows bool) {
		h := newHost(t, windows)
		h.want(t, "one", "1", "two", "2")
		// The same content does not make it the file of the deployer.
		h.Files[h.path("two")] = []byte("2")
		h.refused(t, "the deployer did not put it there")

		delete(h.Files, h.path("two"))
		h.sync(t)
		h.node.Links[h.path("two")] = "/elsewhere"
		h.refused(t, "the deployer did not put it there")
	})
	h := newHost(t, true)
	h.want(t, "one", "1")
	h.Files[h.path("one")+".old"] = []byte("mine")
	h.refused(t, "the deployer did not put it there")
}

// The record is written before the first program, so the next run knows the
// files of one that broke.
func TestSync_BrokenRun(t *testing.T) {
	both(t, func(t *testing.T, windows bool) {
		h := newHost(t, windows)
		h.want(t, "one", "1", "two", "2")
		good := h.spec.Programs[1]
		h.spec.Programs[1].SHA256 = strings.Repeat("0", 64)
		changed, err := Sync(t.Context(), h, h.spec)
		if err == nil || !strings.Contains(err.Error(), "did not arrive whole") || !slices.Equal(changed, []string{"one"}) {
			t.Fatalf("got %v, changed %v", err, changed)
		}
		if h.Files[h.path("two")] != nil {
			t.Error("a program that did not arrive whole is in its place")
		}
		h.spec.Programs[1] = good
		if changed, _ := h.sync(t); !slices.Equal(changed, []string{"two"}) {
			t.Fatalf("the next run changed %v", changed)
		}

		// Nothing is placed when the node cannot be recorded.
		h = newHost(t, windows)
		h.want(t, "one", "1")
		h.spec.Begin = func() error { return errors.New("no list") }
		h.refused(t, "no list")
	})
}

// An upload that was cut leaves a file under its hidden name. It goes when
// the plan does not have the program any more, though it was never placed.
func TestSync_CutUploadOfARemovedProgram(t *testing.T) {
	both(t, func(t *testing.T, windows bool) {
		h := newHost(t, windows)
		h.want(t, "one", "1")
		h.sync(t)
		h.want(t, "one", "1", "two", "2")
		h.fail = "two"
		if _, err := Sync(t.Context(), h, h.spec); err == nil {
			t.Fatal("the upload was not cut")
		}
		h.fail = ""
		cut := (&node{windows: windows}).join(entry{Name: "two", Dir: h.spec.Dir}, uploadSuffix)
		if h.Files[cut] == nil {
			t.Fatalf("the files are %v", h.Files)
		}
		h.want(t, "one", "1")
		if changed, _ := h.sync(t); len(changed) != 0 || h.Files[cut] != nil {
			t.Fatalf("changed %v, files %v", changed, h.Files)
		}
	})
}

// The deployer deletes a directory only when it made it, and the record says
// so. A record without the key is one of a directory that it did not make.
func TestSync_DirectoryOfSomebodyElse(t *testing.T) {
	both(t, func(t *testing.T, windows bool) {
		remove := map[string]func(t *testing.T, h *host){
			"without programs": func(t *testing.T, h *host) { h.want(t); h.sync(t) },
			"decommission": func(t *testing.T, h *host) {
				if err := Remove(t.Context(), h, windows); err != nil {
					t.Fatal(err)
				}
			},
		}
		for name, fn := range remove {
			for _, tt := range []struct {
				name string
				set  func(h *host) // before the first program
				then func(h *host) // after it
				kept bool
			}{
				{"made by the deployer", func(*host) {}, func(*host) {}, false},
				{"there before", func(h *host) { h.node.Dirs[h.spec.Dir] = true }, func(*host) {}, true},
				{"a record without the key", func(*host) {}, func(h *host) {
					var rec map[string]any
					if err := json.Unmarshal(h.Files[h.record()], &rec); err != nil {
						t.Fatal(err)
					}
					data, err := json.Marshal(map[string]any{"programs": rec["programs"]})
					if err != nil {
						t.Fatal(err)
					}
					h.Files[h.record()] = data
				}, true},
			} {
				t.Run(name+"/"+tt.name, func(t *testing.T) {
					h := newHost(t, windows)
					tt.set(h)
					h.want(t, "one", "1")
					h.sync(t)
					tt.then(h)
					// A second version keeps what the record says.
					h.want(t, "one", "2")
					h.sync(t)
					fn(t, h)
					if h.node.Dirs[h.spec.Dir] != tt.kept || len(h.Files) != 0 {
						t.Errorf("directories %v, files %v", h.node.Dirs, h.Files)
					}
				})
			}
		}
	})
	// The directory that the deployer made is a link to another one now.
	h := newHost(t, false)
	h.want(t, "one", "1")
	h.sync(t)
	h.node.Links["/opt/norca/programs"] = "/srv/mine"
	h.node.Dirs["/srv/mine"] = true
	h.want(t)
	h.sync(t)
	if !h.node.Dirs["/srv/mine"] {
		t.Error("the directory behind the link was deleted")
	}
}

// The error says which directory is meant, and what helps: the programs of an
// earlier apply can be in another one than those of the plan.
func TestSync_UnsafeDirectoryIsNamed(t *testing.T) {
	both(t, func(t *testing.T, windows bool) {
		next, parent, nextParent := "/srv/programs", "/opt", "/srv"
		if windows {
			next, parent, nextParent = `D:\new\programs`, `C:\norca-programs`, `D:\new`
		}
		h := newHost(t, windows)
		first := h.spec.Dir
		check := func(what string, err error, parts ...string) {
			t.Helper()
			for _, p := range parts {
				if err == nil || !strings.Contains(err.Error(), p) {
					t.Errorf("%s: no %q in: %v", what, p, err)
				}
			}
		}
		h.want(t, "one", "1")
		h.node.Unsafe[parent] = "has the mode 775"
		_, err := Sync(t.Context(), h, h.spec)
		check("a new directory", err, "programs_dir "+first, parent+" has the mode 775", "or set another programs_dir")
		delete(h.node.Unsafe, parent)
		h.sync(t)

		h.node.Unsafe[parent] = "has the mode 775"
		_, err = Sync(t.Context(), h, h.spec)
		check("the same directory", err, first+", which has the programs of an earlier apply", parent+" has the mode 775", "Another programs_dir does not help")
		h.spec.Dir = next
		_, err = Sync(t.Context(), h, h.spec)
		check("the old directory", err, first+", which has the programs of an earlier apply", parent+" has the mode 775", "Another programs_dir does not help")
		err = Remove(t.Context(), h, windows)
		check("a decommission", err, first+", which has the programs of an earlier apply", parent+" has the mode 775")
		if h.Files[h.path("one")] != nil || len(h.Files) != 2 {
			t.Errorf("the files are %v", h.Files)
		}
		delete(h.node.Unsafe, parent)
		h.node.Unsafe[nextParent] = "has the mode 775"
		_, err = Sync(t.Context(), h, h.spec)
		check("the new directory", err, "programs_dir "+next, nextParent+" has the mode 775", "or set another programs_dir")
	})
}

// A program that goes is deleted whatever its rights are, also when another
// one comes.
func TestSync_RemovedProgramWithOtherRights(t *testing.T) {
	both(t, func(t *testing.T, windows bool) {
		h := newHost(t, windows)
		h.want(t, "gone", "1")
		h.sync(t)
		h.node.Rights[h.path("gone")] = false
		h.want(t, "fresh", "2")
		if changed, _ := h.sync(t); !slices.Equal(changed, []string{"fresh", "gone"}) || h.Files[h.path("gone")] != nil {
			t.Fatalf("changed %v, files %v", changed, h.Files)
		}
	})
}

// For Windows C:\Norca-Programs is C:\norca-programs: the directory is still
// the one that the deployer made.
func TestSync_DirectoryInOtherLettersOnWindows(t *testing.T) {
	h := newHost(t, true)
	h.want(t, "one", "1")
	h.sync(t)
	first := h.spec.Dir
	h.spec.Dir = `C:\Norca-Programs`
	// The node finds everything under both spellings.
	h.node.Dirs[h.spec.Dir] = true
	h.Files[h.path("one")], h.node.Rights[h.path("one")] = h.Files[first+`\one.exe`], true
	for range 3 {
		h.sync(t)
	}
	if rec := string(h.Files[h.record()]); !strings.Contains(rec, "made_dirs") {
		t.Fatalf("the record is %s", rec)
	}
	h.want(t)
	h.sync(t)
	if len(h.node.Dirs) == 2 {
		t.Errorf("the directory is left: %v", h.node.Dirs)
	}
}

// Windows takes no path of more than 259 characters, and none of more than
// 247 for a new directory. The error comes before anything is changed.
func TestSync_LongPathOnWindows(t *testing.T) {
	long := func(n int) string { return `C:\` + strings.Repeat("d", n-3) }
	for _, tt := range []struct {
		name   string
		dir    string
		there  bool // the directory is on the node
		prog   string
		errors []string // nil when it fits
	}{
		{"a new directory", long(214), false, "one", nil},
		{"a new directory, too long", long(215), false, "one", []string{"programs_dir " + long(215), "247"}},
		{"one that is there", long(238), true, "one", nil},
		{"one that is there, too long", long(243), true, "one", []string{"program one", "programs_dir " + long(243), "259"}},
		{"a long name", long(200), false, strings.Repeat("n", 63), []string{"program nnn", "programs_dir", "259"}},
		{"far too long", long(5000), false, "one", []string{"programs_dir", "259"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHost(t, true)
			h.spec.Dir = tt.dir
			if tt.there {
				h.node.Dirs[tt.dir] = true
			}
			h.want(t, tt.prog, "1")
			if tt.errors == nil {
				h.sync(t)
				for _, c := range h.Commands {
					if l := len(connector.PowerShellCommand(c)); l > maxWindowsCommand {
						t.Errorf("a command has %d characters", l)
					}
				}
				return
			}
			h.spec.Begin = func() error { t.Error("the change began"); return nil }
			for _, want := range tt.errors {
				h.refused(t, want)
			}
		})
	}
	// Every character of the path can need two in the command, and the longest
	// path has room even then.
	h := newHost(t, true)
	h.spec.Dir = `C:\` + strings.Repeat("'", 211)
	h.want(t, "one", "1")
	h.sync(t)
	for _, c := range h.Commands {
		if l := len(connector.PowerShellCommand(c)); l > maxWindowsCommand {
			t.Errorf("a command has %d characters", l)
		}
	}
	// Linux has no such limit.
	h = newHost(t, false)
	h.spec.Dir = "/opt/" + strings.Repeat("d/", 200) + "programs"
	h.want(t, "one", "1")
	h.sync(t)
}

// The advice fits the error: rights help only when the rights are wrong.
func TestSync_AdviceFitsTheError(t *testing.T) {
	both(t, func(t *testing.T, windows bool) {
		for why, rights := range map[string]bool{
			"is no directory": false, "is no fixed drive": false, "is the mount point of a volume: use its drive letter": false,
			"has the mode 777: others than root could change the programs": true, "belongs to the user 1000 and not to root": true, "can be changed by Users": true,
		} {
			h := newHost(t, windows)
			h.want(t, "one", "1")
			h.node.Unsafe[h.spec.Dir] = why
			_, err := Sync(t.Context(), h, h.spec)
			if err != nil && strings.Contains(err.Error(), "takeown /a /f") != (windows && rights) {
				t.Errorf("the owner: %v", err)
			}
			if err == nil || !strings.Contains(err.Error(), why) || !strings.Contains(err.Error(), "et another programs_dir") || strings.Contains(err.Error(), "Give the directory") != rights {
				t.Errorf("a new directory: %v", err)
			}
			delete(h.node.Unsafe, h.spec.Dir)
			h.sync(t)
			h.node.Unsafe[h.spec.Dir] = why
			_, err = Sync(t.Context(), h, h.spec)
			if err == nil || !strings.Contains(err.Error(), "Another programs_dir does not help") || strings.Contains(err.Error(), "Give the directory") != rights {
				t.Errorf("with programs: %v", err)
			}
		}
	})
}

func TestSync_RecordNotReadable(t *testing.T) {
	both(t, func(t *testing.T, windows bool) {
		for name, content := range map[string]string{
			"empty": "", "cut": `{"programs": [{"na`, "null": "null", "another file": "{}",
			"a path as name":                  `{"programs": [{"name": "../../etc/passwd", "dir": "DIR"}]}`,
			"a system directory":              `{"programs": [{"name": "sh", "dir": "SYSTEM"}]}`,
			"no absolute directory":           `{"programs": [{"name": "sh", "dir": "programs"}]}`,
			"a system directory that it made": `{"programs": [{"name": "one", "dir": "DIR"}], "made_dirs": ["SYSTEM"]}`,
		} {
			t.Run(name, func(t *testing.T) {
				h := newHost(t, windows)
				quote := strings.NewReplacer("DIR", strings.ReplaceAll(h.spec.Dir, `\`, `\\`),
					"SYSTEM", map[bool]string{false: "/usr/bin", true: `C:\\Windows`}[windows])
				h.Files[h.record()] = []byte(quote.Replace(content))
				h.Files[h.path("one")] = []byte("1")
				h.want(t, "one", "1")
				h.refused(t, "cannot be read, so no program was changed or deleted")
				h.want(t)
				h.refused(t, "cannot be read")
				before := map[string]string{h.record(): string(h.Files[h.record()]), h.path("one"): "1"}
				if err := Remove(t.Context(), h, windows); err == nil {
					t.Error("Remove went on")
				}
				h.unchanged(t, before)
			})
		}
	})
	// On Windows a user can write into C:\ProgramData.
	h := newHost(t, true)
	h.want(t, "one", "1")
	h.sync(t)
	h.node.Unsafe[WindowsDir] = "belongs to a user"
	h.refused(t, "belongs to a user")
	// Without the record nobody knows the programs any more.
	h.refused(t, "takeown /a /f")
	h.refused(t, "Do not delete the record")
}

// The next login can be another one: the record and the programs belong to
// the Administrators.
func TestSync_OwnerOnWindows(t *testing.T) {
	h := newHost(t, true)
	for _, content := range []string{"1", "2"} {
		h.want(t, "one", content)
		h.node.Calls = nil
		h.sync(t)
		if !h.node.Rights[WindowsRecordPath] {
			t.Errorf("the record belongs to the login: %q", h.node.Calls)
		}
	}
}

// A file of a user in programs_dir: the error says how to change the owner.
func TestSync_AdviceForAFile(t *testing.T) {
	h := newHost(t, true)
	h.want(t, "one", "1")
	h.Handler = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "make_dir '") {
			return `error C:\norca-programs\x.dll belongs to HOST\bob and not to the Administrators or SYSTEM`, errors.New("exit status 1"), true
		}
		return h.node.Execute(cmd)
	}
	h.refused(t, "takeown /a /f")
}

// The directory is tested on the node before anything is written.
func TestSync_RefusedDirectory(t *testing.T) {
	for _, tt := range []struct {
		name    string
		windows bool
		set     func(h *host)
		want    string
	}{
		{"a link to /usr/local", false, func(h *host) { h.node.Links["/opt/norca/programs"] = "/usr/local" }, "/usr"},
		{"a parent that is a link", false, func(h *host) { h.node.Links["/opt"] = "/var/opt" }, "/var"},
		{"a link to the applications", false, func(h *host) { h.node.Links["/opt/norca/programs"] = "/opt/norca/apps/x" }, "/opt/norca/apps"},
		{"the applications are a link here", false, func(h *host) { h.node.Links["/opt/norca/apps"] = "/opt/norca/programs" }, "another use"},
		{"the homes are a link here", false, func(h *host) { h.node.Links["/home"] = "/opt/norca" }, "another use"},
		{"a parent that others can write", false, func(h *host) { h.node.Unsafe["/opt/norca"] = "has the mode 777" }, "/opt/norca has the mode 777"},
		{"a parent of a user", false, func(h *host) { h.node.Unsafe["/opt"] = "belongs to the user 1000" }, "/opt belongs to the user 1000"},
		{"a link into Windows", true, func(h *host) { h.node.Links[`C:\norca-programs`] = `C:\Windows\Tools` }, `C:\Windows`},
		{"rights of others on Windows", true, func(h *host) { h.node.Unsafe[`C:\norca-programs`] = "can be changed by Users" }, "can be changed by Users"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHost(t, tt.windows)
			h.want(t, "one", "1")
			h.spec.Begin = func() error { t.Error("the change began"); return nil }
			tt.set(h)
			h.refused(t, tt.want)
			if len(h.copies) != 0 {
				t.Errorf("uploads: %v", h.copies)
			}
		})
	}
	// The way to the programs of an earlier plan is tested too.
	h := newHost(t, false)
	h.want(t, "one", "1")
	h.sync(t)
	h.want(t)
	h.node.Links["/opt/norca/programs"] = "/usr/local/bin"
	h.Files["/usr/local/bin/one"] = []byte("the system's")
	h.refused(t, "/usr")
	if err := Remove(t.Context(), h, false); err == nil {
		t.Error("Remove went on")
	}
}

// Windows: a running program is replaced, and its old file goes at a later
// run. One that is to be deleted stays in the record until it is gone.
func TestSync_RunningOnWindows(t *testing.T) {
	h := newHost(t, true)
	h.want(t, "one", "1")
	h.sync(t)
	file := h.path("one")
	h.node.Running[file] = true
	h.want(t, "one", "2")
	h.sync(t)
	if string(h.Files[file]) != "2" || string(h.Files[file+".old"]) != "1" {
		t.Fatalf("files %v", h.Files)
	}
	h.node.Running[file+".old"] = false
	if changed, _ := h.sync(t); len(changed) != 0 || h.Files[file+".old"] != nil {
		t.Fatalf("changed %v, files %v", changed, h.Files)
	}

	h.node.Running[file] = true
	h.want(t)
	if changed, _ := h.sync(t); len(changed) != 0 || h.Files[h.record()] == nil {
		t.Fatalf("changed %v, files %v", changed, h.Files)
	}
	if err := Remove(t.Context(), h, true); err == nil || !strings.Contains(err.Error(), "still runs") || h.Files[h.record()] == nil {
		t.Fatalf("Remove: %v", err)
	}
	h.node.Running[file] = false
	if changed, _ := h.sync(t); !slices.Equal(changed, []string{"one"}) || len(h.Files) != 0 {
		t.Fatalf("changed %v, files %v", changed, h.Files)
	}
}

func TestSync_NameInOtherLettersOnWindows(t *testing.T) {
	h := newHost(t, true)
	h.want(t, "Tool", "1")
	h.sync(t)
	h.want(t, "tool", "1")
	h.node.Files[h.path("tool")] = h.Files[h.path("Tool")]
	h.node.Rights[h.path("tool")] = true
	h.sync(t)
	if h.Files[h.path("tool")] == nil {
		t.Fatal("the program was deleted under its earlier name")
	}
}

func TestRemove(t *testing.T) {
	both(t, func(t *testing.T, windows bool) {
		h := newHost(t, windows)
		if err := Remove(t.Context(), h, windows); err != nil || len(h.Commands) != 0 {
			t.Fatalf("without a record: %v, %q", err, h.Commands)
		}
		h.want(t, "one", "1", "two", "2")
		h.sync(t)
		h.Files[h.path("mine")] = []byte("mine")
		if err := Remove(t.Context(), h, windows); err != nil {
			t.Fatal(err)
		}
		if len(h.Files) != 1 || h.Files[h.path("mine")] == nil {
			t.Fatalf("the files are %v", h.Files)
		}
	})
}

// cmd.exe takes 8191 characters. The longest single commands have the
// longest names, and a long list is split.
func TestWindowsCommandLength(t *testing.T) {
	n := &node{windows: true}
	dir := `C:\` + strings.Repeat("d", 100)
	name := strings.Repeat("n", 63)
	for _, call := range []string{
		n.call("real_dir", "checked", dir), "system_dirs", n.call("dir_state", dir), n.call("file_state", dir, name), n.call("make_dir", dir), n.call("own", dir, name),
		n.call("clean", dir, name), n.call("place", dir, name, strings.Repeat("a", 64)), n.call("remove", dir, name), n.call("remove_dir", dir),
		n.call("check_record", WindowsDir), n.call("secure_dir", WindowsDir), n.call("move_record", WindowsRecordPath),
		n.call("remove_record", WindowsRecordPath),
	} {
		l := len(connector.PowerShellCommand(windowsScript([]string{call})))
		t.Logf("%d characters: %.20s", l, call)
		if l > maxWindowsCommand {
			t.Errorf("%.20s: %d characters", call, l)
		}
	}
	h := newHost(t, true)
	for range 200 {
		h.spec.Others = append(h.spec.Others, `C:\volumes\`+strings.Repeat("v", 50))
	}
	h.want(t, "one", "1")
	h.sync(t)
	for _, c := range h.Commands {
		if l := len(connector.PowerShellCommand(c)); l > maxWindowsCommand {
			t.Errorf("a command has %d characters", l)
		}
	}
}
