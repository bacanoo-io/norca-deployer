// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
)

// countingNode is a fake node that counts its writes. A preview must leave the
// count at 0.
type countingNode struct {
	*FakeConnector
	writes int
	reads  []string // the files whose content was read
	closed bool
}

func newCountingNode(t *testing.T) *countingNode {
	t.Helper()
	n := &countingNode{FakeConnector: NewFakeConnector()}
	t.Cleanup(func() {
		if n.writes != 0 {
			t.Errorf("%d writes on the node, want none", n.writes)
		}
	})
	return n
}

func (n *countingNode) put(path, content string, mode os.FileMode) {
	n.Files[path], n.Modes[path] = []byte(content), mode
}

func (n *countingNode) ReadFile(p string) ([]byte, error) {
	n.reads = append(n.reads, p)
	return n.FakeConnector.ReadFile(p)
}

func (n *countingNode) CopyFile(r io.Reader, p string, mode os.FileMode) error {
	n.writes++
	return n.FakeConnector.CopyFile(r, p, mode)
}

func (n *countingNode) Chmod(p string, mode os.FileMode) error {
	n.writes++
	return n.FakeConnector.Chmod(p, mode)
}

func (n *countingNode) MkdirAll(p string, mode os.FileMode) error {
	n.writes++
	return n.FakeConnector.MkdirAll(p, mode)
}

func (n *countingNode) Close() error {
	n.closed = true
	return nil
}

// only returns the single change of a preview.
func only(t *testing.T, p *PreviewConn) NodeChange {
	t.Helper()
	changes := p.Changes()
	if len(changes) != 1 {
		t.Fatalf("%d changes, want 1: %+v", len(changes), changes)
	}
	return changes[0]
}

func none(t *testing.T, p *PreviewConn) {
	t.Helper()
	if changes := p.Changes(); len(changes) != 0 {
		t.Fatalf("changes %+v, want none", changes)
	}
}

// Over a normal connection a query and a change are the command itself.
func TestQueryAndChangeOverANormalConnection(t *testing.T) {
	c := NewFakeConnector()
	c.Responses["id"] = "0"
	c.Stderr = "sudo: unable to resolve host x"
	for name, run := range map[string]func() (string, error){
		"query":  func() (string, error) { return Query(c, "id -u") },
		"change": func() (string, error) { return Change(c, "the id", "id -u") },
	} {
		c.Commands = nil
		out, err := run()
		if err != nil || out != "0\n"+c.Stderr || !slices.Equal(c.Commands, []string{"id -u"}) {
			t.Errorf("%s: out=%q err=%v commands=%q", name, out, err, c.Commands)
		}
	}
	if out, err := QueryStdout(c, "id -u"); err != nil || out != "0" {
		t.Errorf("QueryStdout: out=%q err=%v", out, err)
	}
}

func TestPreview_QueriesRun(t *testing.T) {
	n := newCountingNode(t)
	n.Responses["uname"] = "Linux"
	n.Stderr = "a warning"
	p := Preview(n)
	if out, err := Query(p, "uname -s"); err != nil || out != "Linux\na warning" {
		t.Errorf("Query: out=%q err=%v", out, err)
	}
	if out, err := QueryStdout(p, "uname -s"); err != nil || out != "Linux" {
		t.Errorf("QueryStdout: out=%q err=%v", out, err)
	}
	none(t, p)
}

func TestPreview_ChangeIsRecorded(t *testing.T) {
	n := newCountingNode(t)
	n.Responses["systemctl"] = "an answer of the node"
	p := Preview(n)
	out, err := Change(p, "norca is restarted", "systemctl restart norca")
	if err != nil || out != "" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if len(n.Commands) != 0 {
		t.Fatalf("commands %q ran", n.Commands)
	}
	if c := only(t, p); c.Kind != ChangeRun || c.What != "norca is restarted" {
		t.Fatalf("change %+v", c)
	}
}

// A command that nobody marked does not run. It is among the changes too, for
// a caller that drops the error.
func TestPreview_RefusesAnUnmarkedCommand(t *testing.T) {
	for name, run := range map[string]func(Connector, string) (string, error){
		"ExecuteCommand": func(c Connector, cmd string) (string, error) { return c.ExecuteCommand(cmd) },
		"ExecuteStdout":  ExecuteStdout,
	} {
		t.Run(name, func(t *testing.T) {
			n := newCountingNode(t)
			p := Preview(n)
			_, err := run(p, "rm -rf /srv/x\nsecond line")
			if !errors.Is(err, ErrNotCompared) || !strings.Contains(err.Error(), "rm -rf /srv/x") || strings.Contains(err.Error(), "second") {
				t.Fatalf("err = %v", err)
			}
			if len(n.Commands) != 0 {
				t.Fatalf("commands %q ran", n.Commands)
			}
			if c := only(t, p); c.Kind != ChangeUnknown || c.What != "rm -rf /srv/x" {
				t.Fatalf("change %+v", c)
			}
		})
	}
}

func TestPreview_CopyFile(t *testing.T) {
	const path = "/etc/norca.d/norca.hcl"
	t.Run("new", func(t *testing.T) {
		n := newCountingNode(t)
		p := Preview(n)
		if changed, err := SyncFile(p, path, []byte("a = 1\n"), 0o640); err != nil || !changed {
			t.Fatalf("changed=%t err=%v", changed, err)
		}
		c := only(t, p)
		if c.Kind != ChangeCreate || c.What != path || c.Before != nil || string(c.After) != "a = 1\n" || c.BeforeMode != 0 || c.AfterMode != 0o640 {
			t.Fatalf("change %+v", c)
		}
	})
	t.Run("other content", func(t *testing.T) {
		n := newCountingNode(t)
		n.put(path, "a = 0\n", 0o600)
		p := Preview(n)
		if changed, err := SyncFile(p, path, []byte("a = 1\n"), 0o640); err != nil || !changed {
			t.Fatalf("changed=%t err=%v", changed, err)
		}
		c := only(t, p)
		if c.Kind != ChangeUpdate || string(c.Before) != "a = 0\n" || string(c.After) != "a = 1\n" || c.BeforeMode != 0o600 || c.AfterMode != 0o640 {
			t.Fatalf("change %+v", c)
		}
	})
	t.Run("the same", func(t *testing.T) {
		n := newCountingNode(t)
		n.put(path, "a = 1\n", 0o640)
		p := Preview(n)
		if changed, err := SyncFile(p, path, []byte("a = 1\n"), 0o640); err != nil || changed {
			t.Fatalf("changed=%t err=%v", changed, err)
		}
		none(t, p)
	})
	t.Run("empty before", func(t *testing.T) {
		n := newCountingNode(t)
		n.put(path, "", 0o640)
		n.Files[path] = nil
		p := Preview(n)
		if _, err := SyncFile(p, path, []byte("a = 1\n"), 0o640); err != nil {
			t.Fatal(err)
		}
		if c := only(t, p); c.Kind != ChangeUpdate || c.Before == nil {
			t.Fatalf("change %+v: an empty file did exist", c)
		}
	})
}

func TestPreview_Mode(t *testing.T) {
	const path = "/etc/norca.d/tls/key.pem"
	n := newCountingNode(t)
	n.put(path, "key\n", 0o644)
	p := Preview(n)
	for i, want := range []bool{true, false} {
		if changed, err := SyncFile(p, path, []byte("key\n"), 0o600); err != nil || changed != want {
			t.Fatalf("sync %d: changed=%t err=%v", i+1, changed, err)
		}
	}
	if c := only(t, p); c.Kind != ChangeMode || c.What != path || c.BeforeMode != 0o644 || c.AfterMode != 0o600 {
		t.Fatalf("change %+v", c)
	}
	if m, err := p.FileMode(path); err != nil || m != 0o600 {
		t.Fatalf("mode %o err=%v", m, err)
	}
	if err := p.Chmod("/etc/none", 0o600); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Chmod of a missing file: %v", err)
	}
}

// A node without POSIX modes keeps saying so.
func TestPreview_NodeWithoutModes(t *testing.T) {
	const path = `C:\ProgramData\norca\norca.hcl`
	n := newCountingNode(t)
	n.Files[path] = []byte("a\n")
	p := Preview(n)
	if changed, err := SyncFile(p, path, []byte("a\n"), 0o600); err != nil || changed {
		t.Fatalf("changed=%t err=%v", changed, err)
	}
	none(t, p)
	if changed, err := SyncFile(p, path, []byte("b\n"), 0o600); err != nil || !changed {
		t.Fatalf("changed=%t err=%v", changed, err)
	}
	if c := only(t, p); c.Kind != ChangeUpdate || c.BeforeMode != 0 {
		t.Fatalf("change %+v", c)
	}
}

// A later read of a path gives what was recorded, and one path is one change
// with the first content before and the last after.
func TestPreview_LaterReadsSeeTheRecordedContent(t *testing.T) {
	const path = "/etc/norca.d/norca.hcl"
	n := newCountingNode(t)
	n.put(path, "v0\n", 0o640)
	p := Preview(n)
	for _, v := range []string{"v1\n", "v2\n"} {
		if err := p.CopyFile(strings.NewReader(v), path, 0o640); err != nil {
			t.Fatal(err)
		}
		if got, err := p.ReadFile(path); err != nil || string(got) != v {
			t.Fatalf("read %q err=%v, want %q", got, err, v)
		}
	}
	if c := only(t, p); string(c.Before) != "v0\n" || string(c.After) != "v2\n" {
		t.Fatalf("change %+v", c)
	}
	if err := p.CopyFile(strings.NewReader("v0\n"), path, 0o640); err != nil {
		t.Fatal(err)
	}
	none(t, p) // back to what the node has

	if err := p.CopyFile(strings.NewReader("new\n"), "/srv/a/b/new", 0o640); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"/srv/a/b/new", "/srv/a/b", "/srv/a"} {
		if ok, err := p.FileExists(f); err != nil || !ok {
			t.Errorf("%s: exists=%t err=%v", f, ok, err)
		}
	}
	if ok, _ := p.FileExists("/srv/a/bb"); ok {
		t.Error("/srv/a/bb exists")
	}
	got, _ := p.ReadFile("/srv/a/b/new")
	got[0] = 'X' // the reader owns its copy
	if again, _ := p.ReadFile("/srv/a/b/new"); string(again) != "new\n" {
		t.Errorf("the recorded content became %q", again)
	}
}

func TestPreview_MkdirAll(t *testing.T) {
	n := newCountingNode(t)
	n.Dirs["/opt/norca"] = 0o755
	n.Dirs["/etc/norca.d"] = 0o755
	p := Preview(n)
	for range 2 { // the steps call it every time
		for dir, mode := range map[string]os.FileMode{"/opt/norca": 0o755, "/etc/norca.d": 0o750} {
			if err := p.MkdirAll(dir, mode); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := p.MkdirAll("/opt/norca", 0); err != nil { // mode 0 leaves the mode alone
		t.Fatal(err)
	}
	if c := only(t, p); c.Kind != ChangeMode || !c.Dir || c.What != "/etc/norca.d" || c.BeforeMode != 0o755 || c.AfterMode != 0o750 {
		t.Fatalf("change %+v", c)
	}

	p = Preview(n)
	for range 2 {
		if err := p.MkdirAll("/srv/data", 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if c := only(t, p); c.Kind != ChangeCreate || !c.Dir || c.What != "/srv/data" || c.AfterMode != 0o700 {
		t.Fatalf("change %+v", c)
	}
	if ok, err := p.FileExists("/srv/data"); err != nil || !ok {
		t.Fatalf("exists=%t err=%v", ok, err)
	}
}

// The setuid, setgid and sticky bits belong to the mode of a directory, in both
// forms that a mode has them.
func TestPreview_MkdirAllSpecialBits(t *testing.T) {
	for name, tt := range map[string]struct {
		has, mode os.FileMode
		want      bool
	}{
		"sticky is missing":       {0o777, 0o1777, true},
		"sticky as a flag":        {0o777, 0o777 | os.ModeSticky, true},
		"sticky is there":         {0o777 | os.ModeSticky, 0o1777, false},
		"setgid is missing":       {0o755, 0o2755, true},
		"sticky is not wanted":    {0o777 | os.ModeSticky, 0o777, true},
		"setgid by hand stays":    {0o755 | os.ModeSetgid, 0o755, false}, // chmod keeps it
		"setgid beside the bits":  {0o755 | os.ModeSetgid, 0o750, true},
		"no mode leaves the bits": {0o777 | os.ModeSticky, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			n := newCountingNode(t)
			n.Dirs["/srv/v"] = tt.has
			p := Preview(n)
			for range 2 {
				if err := p.MkdirAll("/srv/v", tt.mode); err != nil {
					t.Fatal(err)
				}
			}
			if !tt.want {
				none(t, p)
				return
			}
			c := only(t, p)
			if c.Kind != ChangeMode || ChmodBits(c.BeforeMode) != ChmodBits(tt.has) || ChmodBits(c.AfterMode)&ChmodBits(tt.mode) != ChmodBits(tt.mode) {
				t.Fatalf("change %+v", c)
			}
		})
	}
}

func TestPreview_SyncLocalFile(t *testing.T) {
	local := filepath.Join(t.TempDir(), "norca")
	if err := os.WriteFile(local, []byte("v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	const path = "/opt/norca/bin/norca"
	node := func(t *testing.T, digest string) *countingNode {
		n := newCountingNode(t)
		n.put(path, "v1", 0o755)
		n.Responses["sha256sum "] = digest + "  " + path
		return n
	}
	t.Run("another digest", func(t *testing.T) {
		n := node(t, "aaa")
		p := Preview(n)
		for i, want := range []bool{true, false} {
			if changed, err := SyncLocalFile(p, local, "bbb", path, 0o755, false); err != nil || changed != want {
				t.Fatalf("sync %d: changed=%t err=%v", i+1, changed, err)
			}
		}
		if c := only(t, p); c.Kind != ChangeUpdate || c.What != path || c.Digest != "bbb" || c.Before != nil || c.After != nil || c.AfterMode != 0o755 {
			t.Fatalf("change %+v", c)
		}
		if got := RemoteSHA256(p, path, false); got != "bbb" {
			t.Fatalf("digest %q after the change", got)
		}
	})
	t.Run("the same digest", func(t *testing.T) {
		p := Preview(node(t, "bbb"))
		if changed, err := SyncLocalFile(p, local, "bbb", path, 0o755, false); err != nil || changed {
			t.Fatalf("changed=%t err=%v", changed, err)
		}
		none(t, p)
	})
	t.Run("no local file", func(t *testing.T) {
		if _, err := SyncLocalFile(Preview(node(t, "aaa")), local+"-none", "bbb", path, 0o755, false); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("err = %v: apply fails here too", err)
		}
	})
}

// A binary that an earlier run staged goes with the next apply.
func TestPreview_StagedWindowsBinary(t *testing.T) {
	const exe = `C:\Program Files\norca\bin\norca.exe`
	n := newCountingNode(t)
	n.Files[exe] = []byte("v1")
	n.Responses["if (Test-Path"] = "ABC\r\n"
	p := Preview(n)
	if changed, err := SyncLocalFile(p, "unused", "abc", exe, 0o755, true); err != nil || changed {
		t.Fatalf("changed=%t err=%v", changed, err)
	}
	none(t, p)

	n.Files[exe+PendingSuffix] = []byte("v2")
	if changed, err := SyncLocalFile(p, "unused", "abc", exe, 0o755, true); err != nil || changed {
		t.Fatalf("changed=%t err=%v", changed, err)
	}
	if c := only(t, p); c.Kind != ChangeDelete || c.What != exe+PendingSuffix {
		t.Fatalf("change %+v", c)
	}
	if len(n.reads) != 0 {
		t.Errorf("read %q: a program is not loaded to say that it goes", n.reads)
	}
	for _, cmd := range n.Commands {
		if strings.Contains(cmd, "Remove-Item") {
			t.Errorf("ran %q", cmd)
		}
	}
}

func TestPreview_Remove(t *testing.T) {
	n := newCountingNode(t)
	n.put("/etc/old.conf", "old\n", 0o644)
	p := Preview(n)
	if err := p.CopyFile(strings.NewReader("x"), "/etc/new.conf", 0o644); err != nil {
		t.Fatal(err)
	}
	for path, onNode := range map[string]bool{"/etc/old.conf": true, "/etc/new.conf": false, "/etc/none": false} {
		if had, err := p.Remove(path, onNode); err != nil || had != (path != "/etc/none") {
			t.Errorf("%s: had=%t err=%v", path, had, err)
		}
		if had, err := p.Remove(path, onNode); err != nil || had {
			t.Errorf("%s: there after the removal (err=%v)", path, err)
		}
		if _, err := p.ReadFile(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: read after the removal: %v", path, err)
		}
	}
	if had, err := p.Remove("/etc/link-to-nothing", true); err != nil || !had {
		t.Errorf("a link that leads nowhere: had=%t err=%v", had, err)
	}
	if changes := p.Changes(); len(changes) != 2 || changes[1].What != "/etc/link-to-nothing" || changes[1].Kind != ChangeDelete {
		t.Fatalf("changes %+v", changes)
	}
}

// A deletion that the caller found out goes with what was recorded before.
func TestPreview_RecordOfADeletion(t *testing.T) {
	n := newCountingNode(t)
	p := Preview(n)
	if err := p.CopyFile(strings.NewReader("x"), "/etc/new.conf", 0o644); err != nil {
		t.Fatal(err)
	}
	p.Record(NodeChange{Kind: ChangeDelete, What: "/etc/new.conf"})
	none(t, p)
	p.Record(NodeChange{Kind: ChangeDelete, What: "/etc/old.conf"})
	if c := only(t, p); c.Kind != ChangeDelete || c.What != "/etc/old.conf" {
		t.Fatalf("change %+v", c)
	}
}

// The later steps see a deletion that the caller found out, and a path is one
// change.
func TestPreview_RecordedDeletionIsSeen(t *testing.T) {
	for _, path := range []string{"/etc/x", `C:\norca\x`} {
		n := newCountingNode(t)
		n.put(path, "a\n", 0o644)
		p := Preview(n)
		p.Record(NodeChange{Kind: ChangeDelete, What: path})
		if ok, err := p.FileExists(path); err != nil || ok {
			t.Errorf("%s: exists=%t err=%v after its deletion", path, ok, err)
		}
		if _, err := p.ReadFile(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: read after its deletion: %v", path, err)
		}
		if changed, err := SyncFile(p, path, []byte("b\n"), 0o644); err != nil || !changed {
			t.Errorf("%s: changed=%t err=%v", path, changed, err)
		}
		if c := only(t, p); c.Kind != ChangeUpdate || string(c.After) != "b\n" {
			t.Errorf("change %+v", c)
		}
	}
	p := Preview(newCountingNode(t))
	p.Record(NodeChange{Kind: ChangeDelete, What: "/opt/norca", Dir: true})
	if c := only(t, p); c.Kind != ChangeDelete || !c.Dir {
		t.Errorf("change %+v", c)
	}
}

// One path is one change, and what is recorded twice is there once.
func TestPreview_RecordsOnce(t *testing.T) {
	n := newCountingNode(t)
	n.put("/etc/x", "a\n", 0o644)
	p := Preview(n)
	p.Record(NodeChange{Kind: ChangeUpdate, What: "/etc/x"})
	if err := p.CopyFile(strings.NewReader("b\n"), "/etc/x", 0o644); err != nil {
		t.Fatal(err)
	}
	p.Record(NodeChange{Kind: ChangeUpdate, What: "/etc/x"})
	if c := only(t, p); string(c.After) != "b\n" {
		t.Errorf("change %+v", c)
	}

	p = Preview(n)
	rights := NodeChange{Kind: ChangeUpdate, What: `rights: C:\data\scripts`}
	test := NodeChange{Kind: ChangeRun, What: "tests", EveryTime: true}
	for range 2 {
		p.Record(rights)
		p.Record(test)
	}
	p.Record(NodeChange{Kind: ChangeRun, What: "tests"}) // another one: it counts
	p.Record(NodeChange{Kind: ChangeRun, What: "tests", DependsOn: "a script"})
	var got []string
	for _, c := range p.Changes() {
		got = append(got, fmt.Sprintf("%s %s %t %s", c.Kind, c.What, c.EveryTime, c.DependsOn))
	}
	if want := []string{`update rights: C:\data\scripts false `, "run tests true ", "run tests false ", "run tests false a script"}; !slices.Equal(got, want) {
		t.Errorf("changes %q, want %q", got, want)
	}
}

// A file that this run wrote and removed is no change.
func TestPreview_RemoveOfAWrittenFile(t *testing.T) {
	n := newCountingNode(t)
	n.put("/etc/old.conf", "old\n", 0o644)
	p := Preview(n)
	if err := p.CopyFile(strings.NewReader("x"), "/etc/new.conf", 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/etc/new.conf", "/etc/old.conf"} {
		if _, err := p.Remove(path, path == "/etc/old.conf"); err != nil {
			t.Fatal(err)
		}
	}
	if c := only(t, p); c.Kind != ChangeDelete || c.What != "/etc/old.conf" || string(c.Before) != "old\n" || c.After != nil {
		t.Fatalf("change %+v", c)
	}
}

func TestPreview_LargeFileKeepsOnlyItsDigest(t *testing.T) {
	const path = "/opt/cni/bin/bridge"
	content := bytes.Repeat([]byte("x"), maxPreviewContent)
	p := Preview(newCountingNode(t))
	if err := p.CopyFile(bytes.NewReader(content), path, 0o755); err != nil {
		t.Fatal(err)
	}
	if c := only(t, p); len(c.After) != maxPreviewContent || c.Digest != "" {
		t.Fatalf("a file of the limit: %d bytes, digest %q", len(c.After), c.Digest)
	}

	content = append(content, 'x')
	n := newCountingNode(t)
	n.put(path, "old", 0o755)
	p = Preview(n)
	if err := p.CopyFile(bytes.NewReader(content), path, 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	if c := only(t, p); c.Kind != ChangeUpdate || c.After != nil || c.Digest != hex.EncodeToString(sum[:]) {
		t.Fatalf("change %s %s: %d bytes, digest %q", c.Kind, c.What, len(c.After), c.Digest)
	}
	if _, err := p.ReadFile(path); !errors.Is(err, ErrNotCompared) {
		t.Fatalf("read of a content that was not kept: %v", err)
	}
}

// brokenReads is a node whose files cannot be read.
type brokenReads struct{ *countingNode }

func (brokenReads) ReadFile(string) ([]byte, error) { return nil, errors.New("connection lost") }

// SyncFile takes a failed read for another content. A preview must not call a
// file new because the node did not answer.
func TestPreview_AFailedReadIsNoChange(t *testing.T) {
	n := newCountingNode(t)
	n.put("/etc/x", "a", 0o644)
	p := Preview(brokenReads{n})
	if _, err := SyncFile(p, "/etc/x", []byte("b"), 0o644); err == nil || !strings.Contains(err.Error(), "connection lost") {
		t.Fatalf("err = %v", err)
	}
	none(t, p)
}

func TestPreview_CloseLeavesTheConnectionOpen(t *testing.T) {
	n := newCountingNode(t)
	if err := Preview(n).Close(); err != nil || n.closed {
		t.Fatalf("closed=%t err=%v", n.closed, err)
	}
}

// A cleanup takes away the private files of a call that read something, which
// are really on the node, also after an abort.
func TestPreview_CleanupRuns(t *testing.T) {
	n := &cleaningNode{countingNode: newCountingNode(t)}
	p := Preview(n)
	if err := CleanupNode(p, "rm -f /var/lib/norca-deployer/cli-1.env"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"rm -f /var/lib/norca-deployer/cli-1.env"}; !slices.Equal(n.cleanups, want) || len(n.Commands) != 0 {
		t.Fatalf("cleanups %q commands %q: want the CleanupNode of the connection, which goes on after an abort", n.cleanups, n.Commands)
	}
	none(t, p)
}

type cleaningNode struct {
	*countingNode
	cleanups []string
}

func (n *cleaningNode) CleanupNode(cmd string) error {
	n.cleanups = append(n.cleanups, cmd)
	return nil
}

// The queries of a preview get root as the commands of apply do: with sudo
// and its password on stdin. Only the probe runs as the user.
func TestPreview_KeepsSudoPassword(t *testing.T) {
	const password = "become-password"
	var mu sync.Mutex
	ran := map[string]string{}
	srv := sshtest.Start(t, sshtest.Options{Exec: func(cmd string, stdin []byte) (string, string, uint32) {
		mu.Lock()
		defer mu.Unlock()
		ran[cmd] = string(stdin)
		return "", "", 0
	}})
	conn, err := NewSSHConnector(SSHOptions{Context: context.Background(), Host: srv.Host, Port: srv.Port, User: "deployer",
		Password: "x", HostKeyCallback: ssh.InsecureIgnoreHostKey(), Become: true, BecomePassword: password})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	p := Preview(conn)
	if _, err := ExecuteAsUser(p, "the probe"); err != nil {
		t.Fatal(err)
	}
	if err := SetEscalation(p, EscalationSudo); err != nil {
		t.Fatal(err)
	}
	if _, err := Query(p, "sha256sum /etc/x"); err != nil {
		t.Fatal(err)
	}
	if _, err := QueryStdout(p, "stat /etc/x"); err != nil {
		t.Fatal(err)
	}
	// The escalation the node has reaches the wrapped connection.
	if err := SetEscalation(p, EscalationNone); err != nil {
		t.Fatal(err)
	}
	if _, err := Query(p, "id"); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	for cmd, stdin := range map[string]string{
		"sh -c 'the probe'": "",
		PosixCommand("sha256sum /etc/x", EscalationSudo, true): password + "\n",
		PosixCommand("stat /etc/x", EscalationSudo, true):      password + "\n",
		PosixCommand("id", EscalationNone, true):               "",
	} {
		if got, ok := ran[cmd]; !ok || got != stdin {
			t.Errorf("command %q: ran=%t with %d bytes on stdin, want %d", cmd, ok, len(got), len(stdin))
		}
	}
	if len(ran) != 4 {
		t.Errorf("%d commands, want 4", len(ran))
	}
}

// The standard output of a change alone, as a call of the norca program reads it.
func TestChangeStdout(t *testing.T) {
	c := NewFakeConnector()
	c.Responses["id"] = "0"
	c.Stderr = "sudo: unable to resolve host x"
	if out, err := ChangeStdout(c, "the id", "id -u"); err != nil || out != "0" || !slices.Equal(c.Commands, []string{"id -u"}) {
		t.Errorf("out=%q err=%v commands=%q", out, err, c.Commands)
	}
	n := newCountingNode(t)
	p := Preview(n)
	if out, err := ChangeStdout(p, "the id", "id -u"); err != nil || out != "" || len(n.Commands) != 0 {
		t.Errorf("a preview: out=%q err=%v commands=%q", out, err, n.Commands)
	}
	if c := only(t, p); c.Kind != ChangeRun || c.What != "the id" {
		t.Errorf("change %+v", c)
	}
}

// Without an answer in words a condition is neither true nor false.
func TestHolds(t *testing.T) {
	for name, tt := range map[string]struct {
		out     string
		err     error
		want    bool
		wantErr bool
	}{
		"yes":                    {out: "norca yes\n", want: true},
		"no, with a warning":     {out: "norca no\nsudo: unable to resolve host x"},
		"nothing":                {wantErr: true},
		"the connection is gone": {err: errors.New("EOF"), wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			n := newCountingNode(t)
			n.Handler = func(string) (string, error, bool) { return tt.out, tt.err, true }
			p := Preview(n)
			got, err := Holds(p, "[ -e /etc/x ]")
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Errorf("got %v, %v", got, err)
			}
			if err != nil && !strings.Contains(err.Error(), "[ -e /etc/x ]") {
				t.Errorf("the error does not name the condition: %v", err)
			}
			if len(n.Commands) != 1 || !strings.Contains(n.Commands[0], "\n[ -e /etc/x ]\n") {
				t.Errorf("commands %q", n.Commands)
			}
			none(t, p)
		})
	}
}

// A node that says something else than the word, or nothing, does not answer.
func TestAnswers(t *testing.T) {
	for name, tt := range map[string]struct {
		out string
		err error
		ok  bool
	}{
		"Linux":                  {out: "norca yes\n", ok: true},
		"Windows":                {out: "norca yes\r\n", ok: true},
		"with a warning":         {out: "sudo: unable to resolve host x\nnorca yes\n", ok: true},
		"nothing":                {},
		"something else":         {out: "This account is not available.\n"},
		"the connection is gone": {err: errors.New("EOF")},
	} {
		t.Run(name, func(t *testing.T) {
			n := newCountingNode(t)
			n.Handler = func(string) (string, error, bool) { return tt.out, tt.err, true }
			p := Preview(n)
			if err := Answers(p); (err == nil) != tt.ok || tt.err != nil && !errors.Is(err, tt.err) {
				t.Errorf("got %v", err)
			}
			none(t, p)
		})
	}
}

// A note of the deployer is no change, but a later read sees it.
func TestPreview_Unlist(t *testing.T) {
	n := newCountingNode(t)
	p := Preview(n)
	p.Unlist("/var/lib/note")
	if _, err := SyncFile(p, "/var/lib/note", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := p.ReadFile("/var/lib/note"); err != nil || string(got) != "x" {
		t.Errorf("read %q, %v", got, err)
	}
	none(t, p)
}

func TestPreview_RemoveFile(t *testing.T) {
	n := newCountingNode(t)
	n.put("/etc/old", "x", 0o600)
	p := Preview(n)
	for _, path := range []string{"/etc/old", "/etc/other"} {
		if err := p.RemoveFile(path); err != nil {
			t.Fatal(err)
		}
	}
	if c := only(t, p); c.Kind != ChangeDelete || c.What != "/etc/old" || string(c.Before) != "x" {
		t.Errorf("change %+v", c)
	}
}

func TestPreview_Refuse(t *testing.T) {
	p := Preview(newCountingNode(t))
	if err := p.Refuse("PUT /v1/x"); !errors.Is(err, ErrNotCompared) || !strings.Contains(err.Error(), "PUT /v1/x") {
		t.Errorf("err %v", err)
	}
	if c := only(t, p); c.Kind != ChangeUnknown || c.What != "PUT /v1/x" {
		t.Errorf("change %+v", c)
	}
}

func TestBelowPreview(t *testing.T) {
	n := newCountingNode(t)
	if got := BelowPreview(Preview(n)); got != Connector(n) {
		t.Errorf("got %T", got)
	}
	if got := BelowPreview(n); got != Connector(n) {
		t.Errorf("got %T", got)
	}
}

// A certificate that an apply issues is one change with the reason. The key and
// the group of the key are part of it.
func TestPreview_Explain(t *testing.T) {
	p := Preview(NewFakeConnector())
	for _, f := range []string{"/tls/key.pem", "/tls/cert.pem"} {
		if err := p.CopyFile(strings.NewReader("<mark>"), f, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p.Record(NodeChange{Kind: ChangeRun, What: "TLS file /tls/key.pem"})
	p.Record(NodeChange{Kind: ChangeRun, What: "another"})
	p.Explain("/tls/cert.pem", "issued again (ends in 3 days)", "/tls/key.pem", "TLS file /tls/key.pem")
	got := p.Changes()
	if len(got) != 2 || got[0].What != "/tls/cert.pem" || got[0].Detail != "issued again (ends in 3 days)" || got[1].What != "another" || got[1].Detail != "" {
		t.Errorf("changes %+v", got)
	}
}
