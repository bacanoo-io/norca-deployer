// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// writers are the calls of a store that make or change a file.
func writers(s *Store) map[string]func() (string, error) {
	return map[string]func() (string, error){
		"WriteSecret": func() (string, error) { _, err := s.WriteSecret(s.Path("x"), "v"); return "", err },
		"GossipKey":   func() (string, error) { return s.GossipKey(config.GossipAutoGenerate) },
		"PendingBootstrapSecret": func() (string, error) {
			return s.PendingBootstrapSecret(s.Path("token"))
		},
		"ConfirmBootstrapSecret": func() (string, error) {
			_, err := s.ConfirmBootstrapSecret(s.Path("token"), "v")
			return "", err
		},
		"SaveInstalled": func() (string, error) {
			return "", s.SaveInstalled(&Installed{Region: "eu", path: s.Path("nodes-eu.json")})
		},
		"GeneratedValue": func() (string, error) { return s.GeneratedValue("db", 16) },
		"NKeySeed":       func() (string, error) { return s.NKeySeed("ops") },
		"NKeyPublic":     func() (string, error) { return s.NKeyPublic("ops") },
	}
}

// A store that is open for reading makes no value and writes no file.
func TestOpenReadOnly_Writes(t *testing.T) {
	plan := testPlan(t)
	s := OpenReadOnly(plan, testVault(t))
	for name, write := range writers(s) {
		if v, err := write(); !errors.Is(err, ErrReadOnly) || v != "" {
			t.Errorf("%s: %q, %v", name, v, err)
		}
	}
	if _, err := os.Stat(s.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the state directory is there: %v", err)
	}
}

// What an apply made is read, and a file in plain text stays as it is although
// there is a master key.
func TestOpenReadOnly_Reads(t *testing.T) {
	plan := testPlan(t)
	w, err := Open(plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	made := map[string]string{}
	for _, name := range []string{"GossipKey", "PendingBootstrapSecret", "GeneratedValue", "NKeySeed", "NKeyPublic"} {
		if made[name], err = writers(w)[name](); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	before, err := os.ReadFile(filepath.Join(w.Dir, "gossip.key"))
	if err != nil {
		t.Fatal(err)
	}
	r := OpenReadOnly(plan, testVault(t))
	for name, want := range made {
		if got, err := writers(r)[name](); err != nil || got != want {
			t.Errorf("%s: %q, %v, want %q", name, got, err, want)
		}
	}
	if after, err := os.ReadFile(filepath.Join(w.Dir, "gossip.key")); err != nil || string(after) != string(before) {
		t.Errorf("the gossip key was rewritten: %v", err)
	}
}
