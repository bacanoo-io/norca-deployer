// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMoveFile(t *testing.T) {
	write := func(t *testing.T, path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct{ name, to string }{
		{"in one directory", "new"},
		{"to another directory", "retired/new"},
		{"to a long path", strings.Repeat(strings.Repeat("d", 100)+"/", 3) + "new"},
	} {
		for _, there := range []bool{false, true} {
			t.Run(tt.name, func(t *testing.T) {
				dir := t.TempDir()
				from, to := filepath.Join(dir, "old"), filepath.Join(dir, filepath.FromSlash(tt.to))
				write(t, from, "text")
				write(t, to, "other")
				if !there {
					if err := os.Remove(to); err != nil {
						t.Fatal(err)
					}
				}
				if err := MoveFile(from, to); err != nil {
					t.Fatal(err)
				}
				if data, err := os.ReadFile(to); err != nil || string(data) != "text" {
					t.Errorf("got %q, %v", data, err)
				}
				if _, err := os.Stat(from); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the old name: %v", err)
				}
			})
		}
	}
	t.Run("errors", func(t *testing.T) {
		dir := t.TempDir()
		file := filepath.Join(dir, "file")
		write(t, file, "text")
		for name, tt := range map[string]struct {
			from, to string
			is       error
		}{
			"no file":          {filepath.Join(dir, "none"), filepath.Join(dir, "new"), os.ErrNotExist},
			"no directory":     {file, filepath.Join(dir, "none", "new"), os.ErrNotExist},
			"over a directory": {file, dir, nil},
		} {
			err := MoveFile(tt.from, tt.to)
			if err == nil || !strings.Contains(err.Error(), tt.from) || !strings.Contains(err.Error(), tt.to) || tt.is != nil && !errors.Is(err, tt.is) {
				t.Errorf("%s: %v", name, err)
			}
		}
		if data, err := os.ReadFile(file); err != nil || string(data) != "text" {
			t.Errorf("the file after the errors: %q, %v", data, err)
		}
	})
}

// Another process can read a file at the moment in which it gets a new content or goes away.
// Windows refuses both then, so a run would end in the middle of its changes.
func TestMoveFile_WhileOthersRead(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "new"), filepath.Join(dir, "file")
	if err := os.WriteFile(to, []byte("text"), 0o600); err != nil {
		t.Fatal(err)
	}
	reads := make(chan struct{})
	go func() {
		for {
			if f, err := os.Open(to); err == nil {
				time.Sleep(time.Millisecond) // it reads
				_ = f.Close()
			}
			select {
			case reads <- struct{}{}: // the test changes the file while the next one reads
			case <-t.Context().Done():
				return
			}
		}
	}()
	for range 20 {
		<-reads
		if err := os.WriteFile(from, []byte("text"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := MoveFile(from, to); err != nil {
			t.Fatal(err)
		}
		<-reads
		if err := RemoveFile(to); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, []byte("text"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveFile(to); err != nil {
		t.Fatal(err)
	}
	if err := RemoveFile(to); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a file that is not there: %v", err)
	}
}

// A run reads files that another one replaces, such as the progress of another region. Windows
// refuses to open a file at the moment in which it is replaced.
func TestReadFile_WhileItIsReplaced(t *testing.T) {
	dir := t.TempDir()
	to := filepath.Join(dir, "file")
	if err := os.WriteFile(to, []byte("text"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		var err error
		for i := 0; i < 200 && err == nil; i++ {
			from := filepath.Join(dir, "new")
			if err = os.WriteFile(from, []byte("text"), 0o600); err == nil {
				err = MoveFile(from, to)
			}
		}
		done <- err
	}()
	store := &Store{Dir: dir}
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
			return
		default:
		}
		data, err := ReadFile(to)
		secret, ok, secretErr := store.ReadSecret(to)
		user, userErr := store.ReadUserFile(to)
		if err := errors.Join(err, secretErr, userErr); err != nil || !ok || string(data) != "text" || secret != "text" || string(user) != "text" {
			t.Errorf("%q, %q, %q, %v", data, secret, user, err)
			<-done
			return
		}
	}
}

// A file that is not there, or that is a directory, is told at once.
func TestReadFile_Errors(t *testing.T) {
	dir := t.TempDir()
	if _, err := ReadFile(filepath.Join(dir, "none")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("no file: %v", err)
	}
	if _, err := ReadFile(dir); err == nil {
		t.Error("a directory is read")
	}
}

// Not every directory can be flushed, and that is no reason to stop.
func TestSyncDir(t *testing.T) {
	if err := SyncDir(t.TempDir()); err != nil {
		t.Error(err)
	}
}
