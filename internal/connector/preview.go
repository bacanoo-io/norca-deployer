// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Query runs a command that only reads the node. It is ExecuteCommand, and
// over a PreviewConn it runs too.
func Query(conn Connector, cmd string) (string, error) {
	if p, ok := conn.(*PreviewConn); ok {
		return Query(p.conn, cmd)
	}
	return conn.ExecuteCommand(cmd)
}

// QueryStdout is Query with the standard output alone, as ExecuteStdout.
func QueryStdout(conn Connector, cmd string) (string, error) {
	if p, ok := conn.(*PreviewConn); ok {
		return QueryStdout(p.conn, cmd)
	}
	return ExecuteStdout(conn, cmd)
}

// WithoutOutput is the error of a command without what the command wrote: that can have a secret.
func WithoutOutput(err error) error {
	text, _, cut := strings.Cut(err.Error(), " (output: ")
	if !cut {
		return err
	}
	return &shortError{text, err}
}

type shortError struct {
	text string
	err  error
}

func (e *shortError) Error() string { return e.text }
func (e *shortError) Unwrap() error { return e.err }

// Change runs a command that changes the node. It is ExecuteCommand; a
// PreviewConn records what the command does, in words for a person, and
// answers with an empty output.
func Change(conn Connector, what, cmd string) (string, error) {
	if p, ok := conn.(*PreviewConn); ok {
		p.Record(NodeChange{Kind: ChangeRun, What: what})
		return "", nil
	}
	return conn.ExecuteCommand(cmd)
}

// ChangeStdout is Change with the standard output alone, as ExecuteStdout.
func ChangeStdout(conn Connector, what, cmd string) (string, error) {
	if _, ok := conn.(*PreviewConn); ok {
		return Change(conn, what, cmd)
	}
	return ExecuteStdout(conn, cmd)
}

// Holds asks a Linux node whether a condition of the POSIX shell is true. The node
// answers in words, because the exit status of a condition that is false cannot
// be told from a connection that broke.
func Holds(conn Connector, cond string) (bool, error) {
	out, err := Query(conn, "if {\n"+cond+"\n}; then echo 'norca yes'; else echo 'norca no'; fi")
	if err != nil {
		return false, fmt.Errorf("the node was asked %q: %w (output: %s)", firstLine(cond), err, strings.TrimSpace(out))
	}
	for line := range strings.SplitSeq(out, "\n") {
		switch strings.TrimSpace(line) {
		case "norca yes":
			return true, nil
		case "norca no":
			return false, nil
		}
	}
	return false, fmt.Errorf("the node was asked %q and gave no answer (output: %s)", firstLine(cond), strings.TrimSpace(out))
}

// answersCommand is one that a POSIX shell and PowerShell read alike, so nobody has
// to say which of them the node has.
const answersCommand = "echo 'norca yes'"

// Answers returns an error when the node does not answer any more. Many questions
// take no answer for "no", so a caller that found nothing asks this before it
// believes it. It is for a node of any system.
func Answers(conn Connector) error {
	out, err := Query(conn, answersCommand)
	if err != nil {
		return fmt.Errorf("the node does not answer: %w (output: %s)", err, strings.TrimSpace(out))
	}
	for line := range strings.SplitSeq(out, "\n") {
		if strings.TrimSpace(line) == "norca yes" {
			return nil
		}
	}
	return fmt.Errorf("the node gave no answer (output: %s)", strings.TrimSpace(out))
}

// BelowPreview is the connection that a preview wraps, and any other one
// itself. It is for the private files of a call of the norca program that only
// reads: they must really be on the node, and the call removes them. Nothing
// else may use it.
func BelowPreview(conn Connector) Connector {
	if p, ok := conn.(*PreviewConn); ok {
		return p.conn
	}
	return conn
}

// ChangeKind is what a change does.
type ChangeKind string

// The kinds of changes.
const (
	ChangeCreate ChangeKind = "create"
	ChangeUpdate ChangeKind = "update"
	ChangeDelete ChangeKind = "delete"
	// ChangeMode sets another mode and leaves the content.
	ChangeMode ChangeKind = "mode"
	// ChangeRun is a command that runs.
	ChangeRun ChangeKind = "run"
	// ChangeUnknown is a command that nobody marked as a query or a change.
	// It did not run, so nothing is known about what it would do.
	ChangeUnknown ChangeKind = "unknown"
)

// NodeChange is one change that apply would make on a node.
type NodeChange struct {
	Kind ChangeKind
	// What is the path of a file or a directory, or the description of a
	// command.
	What string
	// Dir says that What is a directory, which has no content.
	Dir bool
	// Before is the content that the node has, nil when it has no such file;
	// After is the content that it gets, nil when the file goes. A large file
	// has neither, nor has a file that a script of a step deletes.
	Before []byte
	After  []byte
	// BeforeMode and AfterMode are the permission bits with the setuid, setgid
	// and sticky bits as the flags of os.FileMode; ChmodBits gives the octal
	// form. They are 0 where there is no file and for a file of a node without
	// POSIX modes (Windows).
	BeforeMode, AfterMode os.FileMode
	// Digest is the SHA256 that a large file gets; its content is not kept.
	Digest string
	// EveryTime marks a command that runs at each apply, whatever the node
	// has: it is no difference.
	EveryTime bool
	// DependsOn names an earlier change whose effect decides about this one,
	// so that it cannot be known before.
	DependsOn string
	// Detail is what Explain says about the change, "" for nothing. The content
	// that such a change has is then a mark, and no content that the node gets.
	Detail string
}

// ErrNotCompared says that a preview cannot tell what a command does.
var ErrNotCompared = errors.New("a command that is not marked as a query or a change")

// maxPreviewContent is the largest content that a preview keeps.
const maxPreviewContent = 1 << 20

// PreviewConn is a connection that reads the node and changes nothing on it:
// the code of apply runs over it, and Changes tells what apply would do.
//
// ReadFile, FileExists, FileMode and the commands of Query go to the node.
// CopyFile, Chmod, MkdirAll and the commands of Change are recorded, and a
// later read of a path that was written gives the recorded content. A query
// sees the node as it is, without the recorded changes.
//
// It has every optional interface of a connection. They are found by a type
// check, so that a missing one would run the commands without sudo in silence.
type PreviewConn struct {
	conn Connector

	mu       sync.Mutex
	paths    map[string]*pathChange
	items    []item // in the order of their first change
	unlisted map[string]bool
	details  map[string]string
}

// item is a change: of a path, or one that is recorded as it is.
type item struct {
	path   *pathChange
	change NodeChange
}

// pathChange is a file or a directory as the node has it and as it is after
// the changes so far.
type pathChange struct {
	path        string
	before, now fileState
}

type fileState struct {
	exists, dir bool
	content     []byte
	// digest is set in place of the content of a large file. That of the node
	// is not asked for: "" with large.
	digest string
	large  bool
	mode   os.FileMode
	// noModes: the node has no POSIX modes.
	noModes bool
}

var (
	_ Connector    = (*PreviewConn)(nil)
	_ StdoutRunner = (*PreviewConn)(nil)
	_ Chmoder      = (*PreviewConn)(nil)
	_ Escalator    = (*PreviewConn)(nil)
	_ Cleaner      = (*PreviewConn)(nil)
)

// Preview wraps a connection. The caller closes the connection itself.
func Preview(conn Connector) *PreviewConn {
	return &PreviewConn{conn: conn, paths: map[string]*pathChange{}, unlisted: map[string]bool{}, details: map[string]string{}}
}

// Changes returns the changes so far, in the order of apply. A path is there
// once, with what the node has before and what it gets at the end, and not at
// all when both are the same.
func (p *PreviewConn) Changes() []NodeChange {
	p.mu.Lock()
	defer p.mu.Unlock()

	var res []NodeChange
	for _, it := range p.items {
		if it.path == nil {
			if !p.listed(it.change) {
				res = append(res, it.change)
			}
		} else if c, ok := it.path.change(); ok && !p.unlisted[it.path.path] {
			c.Detail = p.details[c.What]
			res = append(res, c)
		}
	}
	return res
}

// listed says whether a change that a caller recorded is told already by the
// change of its path, or is not to be told.
func (p *PreviewConn) listed(c NodeChange) bool {
	if p.unlisted[c.What] {
		return true
	}
	known, ok := p.paths[c.What]
	if !ok || c.Kind == ChangeRun || c.Kind == ChangeUnknown {
		return false
	}
	_, changed := known.change()
	return changed
}

// Explain says why a file gets another content that nobody knows yet, such as a
// certificate that apply issues. The caller writes a mark as the content. The
// change of the file stands for those of covers, which are not told.
func (p *PreviewConn) Explain(path, detail string, covers ...string) {
	p.Unlist(covers...)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.details[path] = detail
}

// Unlist keeps the changes of files out of Changes: notes that the deployer
// writes for itself, which say only what the other changes say. A later read
// gives the recorded content all the same.
func (p *PreviewConn) Unlist(paths ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, path := range paths {
		p.unlisted[path] = true
	}
}

// Record adds a change that the caller found out by itself. What is there
// already is not added again: apply makes such a change once. The deletion of a
// path is a change of that path, which the later reads see.
func (p *PreviewConn) Record(c NodeChange) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c.Kind == ChangeDelete && isPath(c.What) {
		if known, ok := p.paths[c.What]; ok {
			known.now = fileState{}
			return
		}
		known := &pathChange{path: c.What, before: fileState{exists: true, dir: c.Dir, large: !c.Dir, content: c.Before,
			mode: c.BeforeMode, noModes: windowsPathRe.MatchString(c.What)}}
		p.paths[c.What] = known
		p.items = append(p.items, item{path: known})
		return
	}
	if slices.ContainsFunc(p.items, func(it item) bool {
		return it.path == nil && it.change.Kind == c.Kind && it.change.What == c.What &&
			it.change.EveryTime == c.EveryTime && it.change.DependsOn == c.DependsOn
	}) {
		return
	}
	p.items = append(p.items, item{change: c})
}

var windowsPathRe = regexp.MustCompile(`^[A-Za-z]:\\`)

// isPath tells the path of a file from the description of something else.
func isPath(what string) bool { return strings.HasPrefix(what, "/") || windowsPathRe.MatchString(what) }

// change is the difference between before and now; false when there is none.
func (c *pathChange) change() (NodeChange, bool) {
	b, n := c.before, c.now
	res := NodeChange{What: c.path, Dir: b.dir || n.dir, Before: b.content, After: n.content,
		BeforeMode: b.mode, AfterMode: n.mode, Digest: n.digest}
	sameMode := b.noModes || n.mode == b.mode
	switch {
	case !b.exists && !n.exists:
		return res, false
	case !b.exists:
		res.Kind = ChangeCreate
	case !n.exists:
		res.Kind = ChangeDelete
	case b.large || n.large || !bytes.Equal(b.content, n.content):
		res.Kind = ChangeUpdate
	case sameMode:
		return res, false
	default:
		res.Kind = ChangeMode
	}
	if b.noModes {
		res.AfterMode = 0
	}
	if n.large {
		res.Before = nil
	}
	return res, true
}

// known returns the state of a path that a change was recorded for.
func (p *PreviewConn) known(path string) (fileState, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.paths[path]
	if !ok {
		return fileState{}, false
	}
	return c.now, true
}

// set records the new state of a path. before is what the node has, and
// counts for the first change of the path only.
func (p *PreviewConn) set(path string, before, now fileState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.paths[path]
	if !ok {
		c = &pathChange{path: path, before: before}
		p.paths[path] = c
		p.items = append(p.items, item{path: c})
	}
	c.now = now
}

// state is what a path is now: as recorded, or as the node has it. The
// content of the node is read for a file that is not a large one.
func (p *PreviewConn) state(path string, withContent bool) (fileState, error) {
	if s, ok := p.known(path); ok {
		return s, nil
	}
	var s fileState
	if withContent {
		content, err := p.conn.ReadFile(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return s, nil
		case err != nil:
			return s, fmt.Errorf("failed to read %s, which is to be compared: %w", path, err)
		}
		s.exists, s.content, s.large = true, content, len(content) > maxPreviewContent
		if s.large {
			s.content = nil
		} else if content == nil {
			s.content = []byte{} // nil says that there is no file
		}
	} else {
		exists, err := p.conn.FileExists(path)
		if err != nil || !exists {
			return s, err
		}
		s.exists, s.large = true, true
	}
	mode, err := p.nodeMode(path)
	if errors.Is(err, errors.ErrUnsupported) {
		s.noModes = true
	} else if err != nil {
		return s, err
	}
	s.mode = mode
	return s, nil
}

// nodeMode is the mode that the node has.
func (p *PreviewConn) nodeMode(path string) (os.FileMode, error) {
	c, ok := p.conn.(Chmoder)
	if !ok {
		return 0, errors.ErrUnsupported
	}
	m, err := c.FileMode(path)
	return chmodMode(m), err
}

// firstLine is what an error or a change shows of a command.
func firstLine(cmd string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(cmd), "\n")
	return line
}

func (p *PreviewConn) refuse(cmd string) (string, error) { return "", p.Refuse(firstLine(cmd)) }

// Refuse records that nobody knows what something does, and returns the error
// that says so.
func (p *PreviewConn) Refuse(what string) error {
	p.Record(NodeChange{Kind: ChangeUnknown, What: what})
	return fmt.Errorf("%w: %s", ErrNotCompared, what)
}

// ExecuteCommand refuses the command with ErrNotCompared: Query and Change say
// what a command does, and this one may be either.
func (p *PreviewConn) ExecuteCommand(cmd string) (string, error) { return p.refuse(cmd) }

// ExecuteStdout implements StdoutRunner and refuses, as ExecuteCommand.
func (p *PreviewConn) ExecuteStdout(cmd string) (string, error) { return p.refuse(cmd) }

// ExecuteAsUser implements Escalator. The command runs: only the probe of the
// facts comes this way, which reads.
func (p *PreviewConn) ExecuteAsUser(cmd string) (string, error) { return ExecuteAsUser(p.conn, cmd) }

// SetEscalation implements Escalator, for the queries that follow.
func (p *PreviewConn) SetEscalation(esc Escalation) error { return SetEscalation(p.conn, esc) }

// CleanupNode implements Cleaner. The command runs: it removes private files
// that a call which reads left on the node, and those are really there.
func (p *PreviewConn) CleanupNode(cmd string) error { return CleanupNode(p.conn, cmd) }

// Close leaves the connection open, which belongs to the caller of Preview.
func (p *PreviewConn) Close() error { return nil }

// ReadFile implements Connector.
func (p *PreviewConn) ReadFile(path string) ([]byte, error) {
	s, ok := p.known(path)
	switch {
	case !ok:
		return p.conn.ReadFile(path)
	case !s.exists:
		return nil, fmt.Errorf("%s is removed: %w", path, fs.ErrNotExist)
	case s.dir || s.large:
		return nil, fmt.Errorf("the content of %s was not kept: %w", path, ErrNotCompared)
	}
	return slices.Clone(s.content), nil
}

// FileExists implements Connector. A directory is there too when a recorded
// file or directory is in it.
func (p *PreviewConn) FileExists(path string) (bool, error) {
	if s, ok := p.known(path); ok {
		return s.exists, nil
	}
	if p.holds(path) {
		return true, nil
	}
	return p.conn.FileExists(path)
}

// holds says whether a recorded path is below dir.
func (p *PreviewConn) holds(dir string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for path, c := range p.paths {
		if rest, ok := strings.CutPrefix(path, dir); ok && c.now.exists && rest != "" && (rest[0] == '/' || rest[0] == '\\') {
			return true
		}
	}
	return false
}

// FileMode implements Chmoder.
func (p *PreviewConn) FileMode(path string) (os.FileMode, error) {
	s, ok := p.known(path)
	switch {
	case !ok:
		return p.nodeMode(path)
	case !s.exists:
		return 0, fmt.Errorf("%s is removed: %w", path, fs.ErrNotExist)
	case s.noModes:
		return 0, errors.ErrUnsupported
	}
	return s.mode, nil
}

// Chmod implements Chmoder.
func (p *PreviewConn) Chmod(path string, mode os.FileMode) error {
	s, err := p.state(path, true)
	switch {
	case err != nil:
		return err
	case !s.exists:
		return fmt.Errorf("failed to set the mode of %s: %w", path, fs.ErrNotExist)
	case s.noModes:
		return errors.ErrUnsupported
	}
	now := s
	now.mode = mode.Perm()
	p.set(path, s, now)
	return nil
}

// CopyFile implements Connector.
func (p *PreviewConn) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	content, err := io.ReadAll(io.LimitReader(src, maxPreviewContent+1))
	if err != nil {
		return fmt.Errorf("failed to read the new content of %s: %w", dest, err)
	}
	if len(content) <= maxPreviewContent {
		return p.write(dest, fileState{content: content, mode: mode.Perm()})
	}
	sum := sha256.New()
	_, _ = sum.Write(content) // a hash never fails
	if _, err := io.Copy(sum, src); err != nil {
		return fmt.Errorf("failed to read the new content of %s: %w", dest, err)
	}
	return p.writeDigest(dest, hex.EncodeToString(sum.Sum(nil)), mode)
}

// writeDigest records a file that is known by its digest.
func (p *PreviewConn) writeDigest(path, sha string, mode os.FileMode) error {
	return p.write(path, fileState{digest: sha, large: true, mode: mode.Perm()})
}

// writtenSHA256 is the digest of a file that a change was recorded for, "" for
// one that is removed.
func (p *PreviewConn) writtenSHA256(path string) (string, bool) {
	s, ok := p.known(path)
	switch {
	case !ok:
		return "", false
	case !s.exists || s.dir:
		return "", true
	case s.large:
		return s.digest, s.digest != ""
	}
	sum := sha256.Sum256(s.content)
	return hex.EncodeToString(sum[:]), true
}

func (p *PreviewConn) write(path string, now fileState) error {
	before, err := p.state(path, !now.large)
	if err != nil {
		return err
	}
	now.exists, now.noModes = true, before.noModes
	p.set(path, before, now)
	return nil
}

// Remove records that a file goes and says whether there was one. onNode is
// what a query found; the changes that are recorded already count more.
func (p *PreviewConn) Remove(path string, onNode bool) (bool, error) {
	s, ok := p.known(path)
	if ok {
		onNode = s.exists
	}
	if !onNode {
		return false, nil
	}
	// A program that waits for a restart is large, and to load it would only
	// show that.
	before, err := p.state(path, !strings.HasSuffix(path, PendingSuffix))
	if err != nil {
		return false, err
	}
	if !before.exists {
		// A link that leads nowhere: there is something, without a content.
		before = fileState{exists: true, content: []byte{}}
	}
	p.set(path, before, fileState{})
	return true, nil
}

// RemoveFile is Remove for a file that nobody asked the node for yet.
func (p *PreviewConn) RemoveFile(path string) error {
	there, err := p.FileExists(path)
	if err == nil {
		_, err = p.Remove(path, there)
	}
	return err
}

// MkdirAll implements Connector: a directory that the node has with the mode
// is no change. The chmod of many nodes leaves a setuid and a setgid bit that a
// mode does not name on a directory, so these are no difference.
func (p *PreviewConn) MkdirAll(dir string, mode os.FileMode) error {
	before, err := p.state(dir, false)
	if err != nil {
		return err
	}
	before.dir, before.large = before.exists, false
	now := before
	now.exists, now.dir = true, true
	if mode != 0 {
		now.mode = chmodMode(mode) | before.mode&(os.ModeSetuid|os.ModeSetgid)
	}
	if !before.exists || (!before.noModes && now.mode != before.mode) {
		p.set(dir, before, now)
	}
	return nil
}
