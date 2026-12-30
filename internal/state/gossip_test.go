// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"errors"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Only a plan that leaves the key to a deployer without one makes a key. An encrypted key that
// this run cannot read is there: GossipKey names the master key that it needs.
func TestStore_MakesGossipKey(t *testing.T) {
	plan := testPlan(t)
	s := New(plan, testVault(t))
	for _, configured := range []string{"", "a2V5"} {
		if s.MakesGossipKey(configured) {
			t.Errorf("%q: a key would be made", configured)
		}
	}
	if !s.MakesGossipKey(config.GossipAutoGenerate) {
		t.Error("AUTO_GENERATE without a key makes none")
	}
	if _, err := s.GossipKey(config.GossipAutoGenerate); err != nil {
		t.Fatal(err)
	}
	if s.MakesGossipKey(config.GossipAutoGenerate) {
		t.Error("a second key would be made")
	}
	s = New(plan, nil)
	if s.MakesGossipKey(config.GossipAutoGenerate) {
		t.Error("a key would be made in place of an encrypted one")
	}
	if _, err := s.GossipKey(config.GossipAutoGenerate); !errors.Is(err, ErrNoMasterKey) {
		t.Errorf("err %v", err)
	}
}
