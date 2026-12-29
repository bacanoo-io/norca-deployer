// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
)

// FakeConnector records commands and file writes. It is meant for tests.
type FakeConnector struct {
	// mu covers the append to Commands: below Limit a command runs beside one
	// that was left behind.
	mu       sync.Mutex
	Commands []string
	Files    map[string][]byte
	Modes    map[string]os.FileMode
	// Dirs are the directories of MkdirAll with their modes.
	Dirs map[string]os.FileMode
	// Responses maps a command prefix to its output; Failures maps a command
	// prefix to an error.
	Responses map[string]string
	Failures  map[string]error
	// Handler, when set, answers every command first; handled=false falls
	// through to Failures and Responses.
	Handler func(cmd string) (out string, err error, handled bool)
	// Stderr is what the node writes to standard error on every command
	// (a warning of sudo): ExecuteCommand returns it after the output, as
	// the real connectors join the two.
	Stderr string
}

func NewFakeConnector() *FakeConnector {
	return &FakeConnector{
		Files:     map[string][]byte{},
		Modes:     map[string]os.FileMode{},
		Dirs:      map[string]os.FileMode{},
		Responses: map[string]string{},
		Failures:  map[string]error{},
	}
}

func (f *FakeConnector) ExecuteCommand(cmd string) (string, error) {
	out, err := f.stdout(cmd)
	if f.Stderr != "" {
		if out != "" {
			out += "\n"
		}
		out += f.Stderr
	}
	return out, err
}

// ExecuteStdout implements StdoutRunner: the answer without Stderr.
func (f *FakeConnector) ExecuteStdout(cmd string) (string, error) {
	return f.stdout(cmd)
}

// stdout is the answer of a command without Stderr.
func (f *FakeConnector) stdout(cmd string) (string, error) {
	f.mu.Lock()
	f.Commands = append(f.Commands, cmd)
	f.mu.Unlock()
	if f.Handler != nil {
		if out, err, ok := f.Handler(cmd); ok {
			return out, err
		}
	}
	for prefix, err := range f.Failures {
		if strings.HasPrefix(cmd, prefix) {
			return "", fmt.Errorf("fake failure: %w", err)
		}
	}
	for prefix, out := range f.Responses {
		if strings.HasPrefix(cmd, prefix) {
			return out, nil
		}
	}
	return "", nil
}

func (f *FakeConnector) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, src); err != nil {
		return err
	}
	f.Files[dest] = buf.Bytes()
	f.Modes[dest] = mode
	return nil
}

func (f *FakeConnector) ReadFile(p string) ([]byte, error) {
	data, ok := f.Files[p]
	if !ok {
		return nil, os.ErrNotExist
	}
	return data, nil
}

func (f *FakeConnector) FileExists(p string) (bool, error) {
	_, file := f.Files[p]
	_, dir := f.Dirs[p]
	return file || dir, nil
}

func (f *FakeConnector) MkdirAll(p string, mode os.FileMode) error {
	if f.Dirs == nil {
		f.Dirs = map[string]os.FileMode{}
	}
	if _, ok := f.Dirs[p]; !ok {
		f.Dirs[p] = 0o755
	}
	if mode != 0 {
		f.Dirs[p] = mode
	}
	return nil
}

var _ Chmoder = (*FakeConnector)(nil)

// FileMode implements Chmoder: the mode of the last write or Chmod; a file
// without one has no modes (errors.ErrUnsupported).
func (f *FakeConnector) FileMode(p string) (os.FileMode, error) {
	if m, ok := f.Dirs[p]; ok {
		return chmodMode(m), nil
	}
	if _, ok := f.Files[p]; !ok {
		return 0, os.ErrNotExist
	}
	m, ok := f.Modes[p]
	if !ok {
		return 0, errors.ErrUnsupported
	}
	return m, nil
}

// Chmod implements Chmoder.
func (f *FakeConnector) Chmod(p string, mode os.FileMode) error {
	if _, ok := f.Files[p]; !ok {
		return os.ErrNotExist
	}
	f.Modes[p] = mode
	return nil
}

func (f *FakeConnector) Close() error { return nil }

// CommandsWithPrefix returns the recorded commands that start with prefix.
func (f *FakeConnector) CommandsWithPrefix(prefix string) []string {
	var res []string
	for _, c := range f.Commands {
		if strings.HasPrefix(c, prefix) {
			res = append(res, c)
		}
	}
	return res
}
