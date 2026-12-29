// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package programs places the standalone programs of the plan on a node:
// files in one directory (programs_dir) that only the administrator of the
// node can write. A record on the node names the files that the deployer put
// there. It replaces and deletes only those.
package programs

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// RecordPath is the record on a Linux node.
const RecordPath = "/var/lib/norca-deployer/programs.json"

// Program is a program for a node.
type Program struct {
	// Name is the name in the plan: the file has it, with .exe on Windows.
	Name string
	// Path is the file on the deployer machine, SHA256 its digest.
	Path, SHA256 string
}

// Spec is what a node gets.
type Spec struct {
	// Host names the node in the log.
	Host    string
	Windows bool
	// Dir is programs_dir of the node, and Others are the directories that it
	// must stay away from (DirsBesidePrograms).
	Dir    string
	Others []string
	// Programs are all programs of the node, none to remove those of an
	// earlier plan.
	Programs []Program
	// Begin, when set, runs before the first change on the node.
	Begin func() error
	// Out receives the log; nil is os.Stdout.
	Out io.Writer
}

// Sync gives the node the programs of the spec: it tests the directory,
// uploads what differs and deletes what the record has and the spec has not.
// It returns the names of the programs that it placed or deleted.
func Sync(ctx context.Context, conn connector.Connector, spec Spec) (changed []string, err error) {
	n := &node{ctx: ctx, conn: conn, host: spec.Host, windows: spec.Windows, out: spec.Out}
	rec, found, err := n.readRecord()
	if err != nil {
		return nil, err
	}
	if !found && len(spec.Programs) == 0 {
		return nil, nil
	}
	if err := n.checkLength(spec.Dir, true, spec.Programs); err != nil {
		return nil, err
	}
	dir, err := n.resolve(spec, &rec)
	if err != nil {
		return nil, err
	}
	old := rec.Programs

	want := map[entry]Program{}
	for _, p := range spec.Programs {
		want[entry{Name: p.Name, Dir: dir}] = p
	}
	states, dirOK, err := n.states(dir, want, old)
	if err != nil {
		return nil, err
	}
	if err := n.checkLength(dir, dirOK, spec.Programs); err != nil {
		return nil, err
	}
	var place, clean, remove []entry
	var own []string
	for _, e := range sorted(want) {
		s := states[n.key(e)]
		// An old name that is written in another way is the same program.
		known := slices.ContainsFunc(old, func(o entry) bool { return n.key(o) == n.key(e) })
		if !known && (s.kind != "none" || s.old) || known && s.kind != "none" && s.kind != "program" {
			return nil, fmt.Errorf("%s is on the node, and the deployer did not put it there: it is left as it is. "+
				"Move it away, or give the program another name", n.join(e, ""))
		}
		if s.kind != "program" || !s.ok || s.sha != want[e].SHA256 {
			place = append(place, e)
		} else if s.old {
			clean = append(clean, e)
		}
	}
	for _, e := range old {
		// Also one that is not there: an upload that was cut can be.
		if !n.has(want, e) {
			remove = append(remove, e)
		}
		// make_dir of Windows tests the rights of all files in the directory,
		// and those of the deployer are replaced or deleted after it.
		if s := states[n.key(e)]; n.windows && n.sameDir(e.Dir, dir) && s.kind == "program" && !s.ok {
			own = append(own, n.call("own", e.Dir, e.Name))
		}
	}
	final := record{Programs: sorted(want), MadeDirs: rec.MadeDirs}
	if len(place)+len(clean)+len(remove) == 0 && (dirOK || len(want) == 0) && slices.Equal(old, final.Programs) {
		return nil, nil
	}

	if p, ok := conn.(*connector.PreviewConn); ok {
		return n.preview(p, dir, dirOK, states, want, place, clean, remove, rec.MadeDirs)
	}
	if spec.Begin != nil {
		if err := spec.Begin(); err != nil {
			return nil, err
		}
	}
	if len(want) > 0 {
		out, err := n.run("programs directory", append(own, n.call("make_dir", dir), n.call("real_dir", "checked", dir))...)
		if err != nil {
			if n.windows {
				err = windowsdir.Advise(err)
			}
			return nil, err
		}
		if slices.Contains(answers(out, "dir"), "made") && !n.madeDir(final, dir) {
			final.MadeDirs = append(final.MadeDirs, dir)
		}
		// The record has the names to come before the first of the files, so
		// a run that breaks leaves no file that nobody knows.
		if err := n.writeRecord(record{Programs: n.union(old, final.Programs), MadeDirs: final.MadeDirs}); err != nil {
			return nil, err
		}
		var cmds []string
		for _, e := range slices.Concat(place, clean) {
			cmds = append(cmds, n.call("clean", e.Dir, e.Name))
		}
		if len(cmds) > 0 {
			if _, err := n.run("programs directory", cmds...); err != nil {
				return nil, err
			}
		}
	}
	for _, e := range place {
		if err := n.upload(e, want[e]); err != nil {
			return changed, fmt.Errorf("program %s: %w", e.Name, err)
		}
		changed = append(changed, e.Name)
	}
	kept, err := n.remove(remove)
	if err != nil {
		return changed, err
	}
	for _, e := range remove {
		if s := states[n.key(e)]; !slices.Contains(kept, e) && (s.kind != "none" || s.old) {
			changed = append(changed, e.Name)
		}
	}
	final.Programs = n.union(final.Programs, kept)
	// A directory that has no program any more goes too, when it is empty and
	// the deployer made it.
	unused := func(d string) bool {
		return !slices.ContainsFunc(final.Programs, func(e entry) bool { return n.sameDir(e.Dir, d) })
	}
	if err := n.removeDirs(slices.DeleteFunc(slices.Clone(final.MadeDirs), func(d string) bool { return !unused(d) })); err != nil {
		return changed, err
	}
	final.MadeDirs = slices.DeleteFunc(final.MadeDirs, unused)
	return changed, n.writeRecord(final)
}

// preview records what Sync is about to do, and returns the names of the
// programs that it would place or delete. The record of the node is not in the
// plan: it says only what the programs say already. That Windows keeps a
// program that still runs shows only when it is deleted.
func (n *node) preview(p *connector.PreviewConn, dir string, dirOK bool, states map[entry]state, want map[entry]Program,
	place, clean, remove []entry, made []string) (changed []string, err error) {
	if !dirOK && len(want) > 0 {
		kind := connector.ChangeCreate
		if there, err := p.FileExists(dir); err != nil {
			return nil, err
		} else if there {
			kind = connector.ChangeUpdate
		}
		p.Record(connector.NodeChange{Kind: kind, What: dir, Dir: true})
	}
	for _, e := range place {
		kind := connector.ChangeCreate
		if states[n.key(e)].kind != "none" {
			kind = connector.ChangeUpdate
		}
		p.Record(connector.NodeChange{Kind: kind, What: n.join(e, ""), Digest: want[e].SHA256})
		changed = append(changed, e.Name)
	}
	for _, e := range clean {
		p.Record(connector.NodeChange{Kind: connector.ChangeRun, What: "the old file of the program " + e.Name + " is deleted"})
	}
	for _, e := range remove {
		if s := states[n.key(e)]; s.kind != "none" || s.old {
			p.Record(connector.NodeChange{Kind: connector.ChangeDelete, What: n.join(e, "")})
			changed = append(changed, e.Name)
		}
	}
	unused := slices.DeleteFunc(slices.Clone(made), func(d string) bool {
		return slices.ContainsFunc(sorted(want), func(e entry) bool { return n.sameDir(e.Dir, d) })
	})
	return changed, n.previewDirs(p, unused, remove)
}

// previewDirs records the deletion of those of the directories in which nothing
// stays without the programs of remove, as removeDirs deletes them.
func (n *node) previewDirs(p *connector.PreviewConn, dirs []string, remove []entry) error {
	for _, d := range dirs {
		out, err := n.read("programs directory", n.call("dir_names", d))
		if err != nil {
			return err
		}
		stays := slices.ContainsFunc(answers(out, "name"), func(name string) bool {
			return !slices.ContainsFunc(remove, func(e entry) bool { return n.sameDir(e.Dir, d) && n.goesWith(e, name) })
		})
		if len(answers(out, "dir")) > 0 && !stays {
			p.Record(connector.NodeChange{Kind: connector.ChangeDelete, What: d, Dir: true})
		}
	}
	return nil
}

// goesWith says whether a file in the directory of a program is deleted with it:
// the program, what a cut upload left, and the file that Windows renamed.
func (n *node) goesWith(e entry, name string) bool {
	program := n.join(entry{Name: e.Name}, "")[1:]
	if n.windows {
		name, program = strings.ToLower(name), strings.ToLower(program)
	}
	return name == program || strings.HasPrefix(name, "."+program+uploadSuffix) || n.windows && name == program+".old"
}

// Remove deletes the programs of the record, and the record, from a node
// that is decommissioned.
func Remove(ctx context.Context, conn connector.Connector, windows bool) error {
	n := &node{ctx: ctx, conn: conn, windows: windows, out: io.Discard}
	rec, found, err := n.readRecord()
	if err != nil || !found {
		return err
	}
	if _, err := n.resolve(Spec{Windows: windows}, &rec); err != nil {
		return err
	}
	old := rec.Programs
	if p, ok := conn.(*connector.PreviewConn); ok {
		for _, e := range old {
			there, err := conn.FileExists(n.join(e, ""))
			if err != nil {
				return err
			}
			if there {
				p.Record(connector.NodeChange{Kind: connector.ChangeDelete, What: n.join(e, "")})
			}
		}
		return n.previewDirs(p, rec.MadeDirs, old)
	}
	kept, err := n.remove(old)
	if err != nil {
		return err
	}
	if len(kept) > 0 {
		// The record stays, so the next apply finds the files.
		return fmt.Errorf("the program %s still runs, so it cannot be deleted: stop it and apply again", n.join(kept[0], ""))
	}
	if err := n.removeDirs(rec.MadeDirs); err != nil {
		return err
	}
	return n.writeRecord(record{})
}

// record is the content of the record.
type record struct {
	Programs []entry `json:"programs"`
	// MadeDirs are the directories that the deployer made. It deletes no
	// other one.
	MadeDirs []string `json:"made_dirs,omitempty"`
}

// entry is a program that the deployer put on the node: its name in the plan
// and its directory without links.
type entry struct {
	Name string `json:"name"`
	Dir  string `json:"dir"`
}

func sorted(want map[entry]Program) []entry {
	var res []entry
	for e := range want {
		res = append(res, e)
	}
	slices.SortFunc(res, compare)
	return res
}

func compare(a, b entry) int {
	if c := strings.Compare(a.Dir, b.Dir); c != 0 {
		return c
	}
	return strings.Compare(a.Name, b.Name)
}

// state is what a node has under the name of a program: none, a program (a
// file, with its digest), a link, or another thing.
type state struct {
	kind, sha string
	// ok: only the administrator can write the file, and all can run it.
	ok bool
	// old: Windows has the file that a running program was renamed to.
	old bool
}

// node runs the commands on a node.
type node struct {
	ctx     context.Context //nolint:containedctx // one node lives as long as one call of Sync or Remove
	conn    connector.Connector
	host    string
	windows bool
	out     io.Writer
}

func (n *node) recordPath() string {
	if n.windows {
		return WindowsRecordPath
	}
	return RecordPath
}

// key is what the node takes for the same file.
func (n *node) key(e entry) entry {
	if n.windows {
		return entry{Name: strings.ToLower(e.Name), Dir: strings.ToLower(e.Dir)}
	}
	return e
}

func (n *node) sameDir(a, b string) bool { return n.key(entry{Dir: a}) == n.key(entry{Dir: b}) }

func (n *node) madeDir(rec record, dir string) bool {
	return slices.ContainsFunc(rec.MadeDirs, func(d string) bool { return n.sameDir(d, dir) })
}

func (n *node) has(want map[entry]Program, e entry) bool {
	for w := range want {
		if n.key(w) == n.key(e) {
			return true
		}
	}
	return false
}

func (n *node) union(a, b []entry) []entry {
	res := slices.Clone(a)
	for _, e := range b {
		if !slices.ContainsFunc(res, func(o entry) bool { return n.key(o) == n.key(e) }) {
			res = append(res, e)
		}
	}
	slices.SortFunc(res, compare)
	return res
}

// join is the path of a program on the node; temp is the end of the hidden
// name of an upload.
func (n *node) join(e entry, temp string) string {
	name, sep := e.Name, "/"
	if n.windows {
		name, sep = name+".exe", `\`
	}
	if temp != "" {
		name = "." + name + temp
	}
	return strings.TrimSuffix(e.Dir, sep) + sep + name
}

// uploadSuffix is the end of the name of an upload.
const uploadSuffix = ".norca-new"

// call is a command: a function of the platform with quoted arguments.
func (n *node) call(name string, args ...string) string {
	quote := connector.ShellQuote
	if n.windows {
		quote = connector.PSQuote
	}
	for _, a := range args {
		name += " " + quote(a)
	}
	return name
}

// run runs commands that change the node, each a call, in one step and returns
// the output, also that of a command that failed. A preview does not come here:
// Sync and Remove record what they would do before the first of them.
func (n *node) run(name string, calls ...string) (string, error) {
	return n.exec(name, false, calls)
}

// read is run for calls that only read. They run over a preview too.
func (n *node) read(name string, calls ...string) (string, error) {
	return n.exec(name, true, calls)
}

func (n *node) exec(name string, reads bool, calls []string) (string, error) {
	s := step.Step{Name: name, Apply: strings.Join(calls, "\n"), Functions: posixFunctions}
	if n.windows {
		s.Functions, s.PowerShell = "", true
		s.Apply = windowsScript(calls)
		// The command line of Windows is short.
		if len(calls) > 1 && len(connector.PowerShellCommand(s.Apply)) > maxWindowsCommand {
			half := len(calls) / 2
			first, err := n.exec(name, reads, calls[:half])
			if err != nil {
				return first, err
			}
			second, err := n.exec(name, reads, calls[half:])
			return first + "\n" + second, err
		}
	}
	if reads {
		s.Preview = s.Apply
	} else {
		s.EveryTime = true
	}
	res, err := (&step.Executor{Conn: n.conn, Host: n.host, Windows: n.windows, Out: n.out}).Run(n.ctx, &s)
	if res == nil {
		return "", err
	}
	return res.Output, err
}

// answers are the lines of an output that start with a word, without it.
func answers(out, word string) []string {
	var res []string
	for line := range strings.SplitSeq(out, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), word+" "); ok {
			res = append(res, rest)
		}
	}
	return res
}

// readRecord reads the record. One that cannot be read is an error: without
// it nobody knows which files are the deployer's.
func (n *node) readRecord() (rec record, found bool, err error) {
	p := n.recordPath()
	unreadable := func(err error) (record, bool, error) {
		return record{}, false, fmt.Errorf("the record of the programs, %s, cannot be read, so no program was changed or deleted: %w", p, err)
	}
	ok, err := n.conn.FileExists(p)
	if err != nil {
		return unreadable(err)
	}
	if !ok {
		return record{}, false, nil
	}
	if n.windows {
		if _, err := n.read("programs record", n.call("check_record", WindowsDir)); err != nil {
			return unreadable(fmt.Errorf("%w. Do not delete the record: the deployer would not know its programs on this node any more", windowsdir.Advise(err)))
		}
	}
	data, err := n.conn.ReadFile(p)
	if err != nil {
		return unreadable(err)
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return unreadable(err)
	}
	if rec.Programs == nil {
		return unreadable(errors.New("it has no programs"))
	}
	dirs := slices.Clone(rec.MadeDirs)
	for _, e := range rec.Programs {
		if !config.ValidProgramName(e.Name) {
			return unreadable(fmt.Errorf("the name %q is not one of a program", e.Name))
		}
		dirs = append(dirs, e.Dir)
	}
	for _, d := range dirs {
		if err := config.RefusedProgramsDir(d, n.windows, nil); err != nil {
			return unreadable(err)
		}
	}
	return rec, true, nil
}

// writeRecord writes the record, or deletes one without programs.
func (n *node) writeRecord(rec record) error {
	fail := func(err error) error { return fmt.Errorf("the record of the programs: %w", err) }
	if len(rec.Programs) == 0 {
		if _, err := n.run("programs record", n.call("remove_record", n.recordPath())); err != nil {
			return fail(err)
		}
		return nil
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fail(err)
	}
	data = append(data, '\n')
	if !n.windows {
		s := step.Step{
			Name:  "programs record",
			Dirs:  []step.Dir{{Path: path.Dir(RecordPath), Mode: 0o700}},
			Files: []step.File{{Path: RecordPath, Mode: 0o600, Content: data}},
		}
		if _, err := (&step.Executor{Conn: n.conn, Host: n.host, Out: n.out}).Run(n.ctx, &s); err != nil {
			return fail(err)
		}
		return nil
	}
	if _, err := n.run("programs record", n.call("check_record", WindowsDir), n.call("secure_dir", WindowsDir),
		n.call("discard", WindowsRecordPath+uploadSuffix)); err != nil {
		return fail(windowsdir.Advise(err))
	}
	// Windows has no rename over a file in the connector: the record goes to
	// a second name first, so that it is never cut.
	if err := n.conn.CopyFile(bytes.NewReader(data), WindowsRecordPath+uploadSuffix, 0o600); err != nil {
		return fail(err)
	}
	// It takes the rights of the file that it replaces, so its own come last.
	if _, err := n.run("programs record", n.call("move_record", WindowsRecordPath), n.call("own_file", WindowsRecordPath)); err != nil {
		return fail(err)
	}
	return nil
}

// resolve tests the directory of the spec, when it has programs, and those of
// the record on the node. It returns the first without links, and changes
// those of the record to it. A directory that the deployer made and that is a
// link now is not its own any more.
func (n *node) resolve(spec Spec, rec *record) (string, error) {
	old := rec.Programs
	var checked, calls []string
	if len(spec.Programs) > 0 {
		checked = append(checked, spec.Dir)
	}
	for _, e := range old {
		if !slices.ContainsFunc(checked, func(d string) bool { return n.sameDir(d, e.Dir) }) {
			checked = append(checked, e.Dir)
		}
	}
	for _, d := range checked {
		calls = append(calls, n.call("real_dir", "checked", d))
	}
	for _, d := range config.SystemDirs(n.windows) {
		calls = append(calls, n.call("real_dir", "system", d))
	}
	if n.windows {
		calls = append(calls, "system_dirs")
	}
	others := slices.Clone(spec.Others)
	for _, d := range others {
		// Such a path leads to no place that a program could be in.
		if !config.AbsoluteDir(d, n.windows) {
			continue
		}
		calls = append(calls, n.call("real_dir", "other", d))
	}
	refused := func(i int, err error, link bool) error {
		return n.refusedDir(checked[i], i == 0 && len(spec.Programs) > 0,
			slices.ContainsFunc(old, func(e entry) bool { return n.sameDir(e.Dir, checked[i]) }), link, err)
	}
	out, err := n.read("programs directory", calls...)
	if err != nil {
		// The directories before the refused one have their answers.
		if i := len(answers(out, "checked")); i < len(checked) && len(answers(out, "error")) > 0 {
			err = refused(i, err, false)
		}
		return "", err
	}
	real := map[string][]string{}
	for _, how := range []string{"checked", "system", "other"} {
		for _, d := range answers(out, how) {
			if n.windows {
				name, err := base64.StdEncoding.DecodeString(d)
				if err != nil {
					return "", fmt.Errorf("programs directory: the answer of the node cannot be read: %q", d)
				}
				d = string(name)
			}
			real[how] = append(real[how], d)
		}
	}
	if len(real["checked"]) != len(checked) {
		return "", fmt.Errorf("programs directory: the node did not answer (output: %q)", out)
	}
	resolved := map[entry]string{} // by the key of the directory
	for i, d := range checked {
		to := real["checked"][i]
		avoid := real["system"]
		if i == 0 && len(spec.Programs) > 0 {
			avoid = slices.Concat(avoid, others, real["other"])
		}
		if err := config.RefusedProgramsDir(to, n.windows, avoid); err != nil {
			if to != d {
				err = fmt.Errorf("%s leads to another place: %w", d, err)
			}
			return "", refused(i, fmt.Errorf("programs directory: %w", err), true)
		}
		resolved[n.key(entry{Dir: d})] = to
	}
	rec.MadeDirs = slices.DeleteFunc(rec.MadeDirs, func(d string) bool { return !n.sameDir(resolved[n.key(entry{Dir: d})], d) })
	for i := range old {
		old[i].Dir = resolved[n.key(entry{Dir: old[i].Dir})]
	}
	return resolved[n.key(entry{Dir: spec.Dir})], nil
}

// refusedDir adds to the error of a directory which one it is, that of the
// plan or that of the programs that are on the node, and what helps. Nothing
// is deleted in a directory that others can change: they could lead the
// deletion to another file.
func (n *node) refusedDir(dir string, planned, old, link bool, err error) error {
	wrongRights := slices.ContainsFunc([]string{" belongs to ", " has the mode ", " can be changed by "},
		func(s string) bool { return strings.Contains(err.Error(), s) })
	var help string
	switch {
	case link:
		help = "Take away the link"
	case !wrongRights:
		// A file, or a drive or a link that does not fit.
		help = "Put a directory there that the deployer can use"
	case n.windows:
		help = "Give the directory that is named to the Administrators (takeown /a /f <path>), and take the rights to change it from all others (icacls)"
	default:
		help = "Give the directory that is named to root alone (chown root, chmod go-w)"
	}
	if !old {
		return fmt.Errorf("programs_dir %s cannot be used: %w. %s, or set another programs_dir", dir, err, help)
	}
	which := dir
	if planned {
		which = "programs_dir " + dir
	}
	return fmt.Errorf("%s, which has the programs of an earlier apply, cannot be used: %w. %s, and apply again. "+
		"Another programs_dir does not help, because the deployer deletes nothing on such a way", which, err, help)
}

// checkLength stops before the first change when a path or a command is too
// long for Windows, with the longest that the deployer needs there. A new
// directory gets a longer name first (new_dir). there: the directory is on
// the node, or nobody knows yet.
func (n *node) checkLength(dir string, there bool, programs []Program) error {
	if !n.windows {
		return nil
	}
	units := func(s string) int { return len(utf16.Encode([]rune(s))) }
	for _, p := range programs {
		e := entry{Name: p.Name, Dir: dir}
		if l := units(n.join(e, uploadSuffix)); l > maxWindowsPath {
			return fmt.Errorf("program %s: its path has up to %d characters during the upload, and Windows takes %d: "+
				"the programs_dir %s or the name of the program is too long", p.Name, l, maxWindowsPath, dir)
		}
	}
	if l := units(dir) + newDirSuffix; !there && l > maxWindowsDir {
		return fmt.Errorf("programs_dir %s is too long: a new directory needs %d characters, and Windows takes %d", dir, l, maxWindowsDir)
	}
	for _, p := range programs {
		for _, c := range []string{n.call("make_dir", dir), n.call("place", dir, p.Name, p.SHA256)} {
			if l := len(connector.PowerShellCommand(windowsScript([]string{c}))); l > maxWindowsCommand {
				return fmt.Errorf("programs_dir %s is too long: a command with it has %d characters, and Windows takes %d", dir, l, maxWindowsCommand)
			}
		}
	}
	return nil
}

// states reads what the node has under the names of the programs. dirOK is
// true when dir has its rights.
func (n *node) states(dir string, want map[entry]Program, old []entry) (res map[entry]state, dirOK bool, err error) {
	entries := n.union(old, sorted(want))
	var calls []string
	if len(want) > 0 {
		calls = append(calls, n.call("dir_state", dir))
	}
	for _, e := range entries {
		calls = append(calls, n.call("file_state", e.Dir, e.Name))
	}
	if len(calls) == 0 {
		return nil, false, nil
	}
	out, err := n.read("programs", calls...)
	if err != nil {
		return nil, false, err
	}
	files := answers(out, "file")
	if len(files) != len(entries) {
		return nil, false, fmt.Errorf("programs: the node did not answer (output: %q)", out)
	}
	res = map[entry]state{}
	for i, e := range entries {
		f := strings.Fields(files[i])
		if len(f) != 4 {
			return nil, false, fmt.Errorf("programs: the answer of the node cannot be read: %q", files[i])
		}
		res[n.key(e)] = state{kind: f[0], sha: f[1], ok: f[2] == "ok", old: f[3] == "old"}
	}
	return res, slices.Contains(answers(out, "dir"), "ok"), nil
}

// upload copies a program next to its place and moves it there when it
// arrived whole.
func (n *node) upload(e entry, p Program) error {
	f, err := os.Open(p.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := n.conn.CopyFile(f, n.join(e, uploadSuffix), 0o700); err != nil {
		return err
	}
	_, err = n.run("programs", n.call("place", e.Dir, e.Name, p.SHA256))
	return err
}

// remove deletes programs. It returns those that Windows keeps because they
// run.
func (n *node) remove(entries []entry) (kept []entry, err error) {
	if len(entries) == 0 {
		return nil, nil
	}
	calls := make([]string, 0, len(entries))
	for _, e := range entries {
		calls = append(calls, n.call("remove", e.Dir, e.Name))
	}
	out, err := n.run("programs", calls...)
	if err != nil {
		return nil, err
	}
	results := answers(out, "remove")
	if len(results) != len(entries) {
		return nil, fmt.Errorf("programs: the node did not answer (output: %q)", out)
	}
	for i, e := range entries {
		if results[i] == "kept" {
			kept = append(kept, e)
		}
	}
	return kept, nil
}

// removeDirs deletes those of the directories that are empty.
func (n *node) removeDirs(dirs []string) error {
	calls := make([]string, 0, len(dirs))
	for _, d := range dirs {
		calls = append(calls, n.call("remove_dir", d))
	}
	if len(calls) == 0 {
		return nil
	}
	_, err := n.run("programs directory", calls...)
	return err
}
