// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestStore_Restore(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	if got, err := s.LoadRestore("eu"); got != nil || err != nil {
		t.Fatalf("without a file: %v, %v", got, err)
	}
	want := Restore{ID: "ab12", Region: "eu", StartedAt: time.Date(2026, 12, 30, 9, 15, 0, 0, time.UTC),
		Backup: "20261224T140000Z-7", BackupTime: time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC), BackupIndex: 7,
		First: "s1", Begun: 4, Done: 3, Accessor: "x", TokenSource: "--token-file", Paused: []string{"web"}}
	if err := s.SaveRestore(&want); err != nil {
		t.Fatal(err)
	}
	if got, err := s.LoadRestore("eu"); err != nil || !reflect.DeepEqual(*got, want) {
		t.Errorf("read %+v, %v", got, err)
	}
	if got, err := s.LoadRestore("us"); got != nil || err != nil {
		t.Errorf("another region: %v, %v", got, err)
	}

	if err := os.MkdirAll(filepath.Join(s.RestoreDir("eu"), "copy"), 0o700); err != nil {
		t.Fatal(err)
	}
	if id, err := s.EndedRestore("eu"); id != "" || err != nil {
		t.Errorf("before its end: %q, %v", id, err)
	}
	if err := s.EndRestore(&want); err != nil {
		t.Fatal(err)
	}
	if id, err := s.EndedRestore("eu"); id != "ab12" || err != nil {
		t.Errorf("after its end: %q, %v", id, err)
	}
	for _, path := range []string{s.RestorePath("eu"), s.RestoreDir("eu")} {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s is left: %v", path, err)
		}
	}
	for range 2 {
		if err := s.ForgetEndedRestore("eu"); err != nil {
			t.Fatal(err)
		}
		if id, err := s.EndedRestore("eu"); id != "" || err != nil {
			t.Errorf("after it was forgotten: %q, %v", id, err)
		}
	}
}

// A file that lacks what the next step needs is a fault, and no restore that begins at its start.
func TestStore_RestoreFault(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	for _, text := range []string{"", "{}", `{"id":"a","region":"us","backup":"b","first_server":"s","done":2}`,
		`{"id":"a","region":"eu","backup":"b","done":2}`, `{"id":"a","region":"eu","backup":"b","first_server":"s"}`,
		`{"region":"eu","backup":"b","first_server":"s","done":2}`, `{"id":"a","region":"eu","first_server":"s","done":2}`} {
		if err := os.WriteFile(s.RestorePath("eu"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := s.LoadRestore("eu"); err == nil {
			t.Errorf("%q gives %+v", text, got)
		}
	}
}

func TestStore_RestoreReadOnly(t *testing.T) {
	s := &Store{Dir: t.TempDir(), readOnly: true}
	r := &Restore{ID: "a", Region: "eu"}
	if err := errors.Join(s.SaveRestore(r), s.EndRestore(r)); !errors.Is(err, ErrReadOnly) {
		t.Errorf("err = %v", err)
	}
	if files, _ := os.ReadDir(s.Dir); len(files) > 0 {
		t.Errorf("wrote %v", files)
	}
}
