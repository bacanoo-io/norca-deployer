// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"strings"
	"testing"
)

func TestValidateKeyring(t *testing.T) {
	for _, k := range []*KeyringConfig{
		nil,
		{},
		{Seal: "shares"},
		{Seal: "shares", Shares: 5, Threshold: 3},
		{Seal: "shares", Shares: 2},    // the threshold defaults to shares
		{Seal: "shares", Threshold: 5}, // of the default 5 shares
		{Seal: "shares", Shares: 255, Threshold: 255},
		{Seal: "aead"},
	} {
		p := validPlan()
		p.Keyring = k
		if err := p.Validate(); err != nil {
			t.Errorf("%+v: %v", k, err)
		}
	}
	for want, k := range map[string]*KeyringConfig{
		"keyring.seal is required":                                  {Shares: 5},
		"keyring.shares must be between 2 and 255, not 1":           {Seal: "shares", Shares: 1},
		"keyring.shares must be between 2 and 255, not 256":         {Seal: "shares", Shares: 256},
		"keyring.threshold must be between 2 and shares (5), not 6": {Seal: "shares", Threshold: 6},
		"keyring.threshold must be between 2 and shares (3), not 1": {Seal: "shares", Shares: 3, Threshold: 1},
		"the aead seal has no shares or threshold":                  {Seal: "aead", Threshold: 2},
		`keyring.seal "awskms" is not implemented yet`:              {Seal: "awskms"},
		`keyring.seal "vault" must be shares or aead`:               {Seal: "vault"},
	} {
		p := validPlan()
		p.Keyring = k
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: got %v, want an error with %q", k, err, want)
		}
	}
}

// validate warns about what the shares seal means for an apply;
// aead and no keyring section are silent.
func TestKeyringWarning(t *testing.T) {
	for seal, want := range map[string]bool{"": false, "aead": false, "shares": true} {
		p := validPlan()
		if seal != "" {
			p.Keyring = &KeyringConfig{Seal: seal}
		}
		found := false
		for _, w := range p.Warnings() {
			found = found || strings.Contains(w, "keyring: with the shares seal every server that apply starts or restarts is sealed")
		}
		if found != want {
			t.Errorf("seal %q: warning %v, want %v", seal, found, want)
		}
	}
}
