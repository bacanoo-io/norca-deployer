// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"fmt"
	"slices"
)

// KeyringConfig is the keyring block written into the server block of every
// server: the seal of the keyring of the region, which wraps the root keys
// of the keyring and the key of the built-in secret store on the disks of
// the servers. All servers of a region must have the same seal.
//
// The deployer only writes the block. It never holds, prints or enters the
// unseal shares of the shares seal: they come from norca operator keyring
// rewrap -to shares, and a server the apply restarts is sealed until its
// holders unseal it (norca operator unseal). The master key of the deployer
// (secret create-key) is another key: it encrypts the secrets of the plan
// on the machine of the deployer, and the servers never see it.
type KeyringConfig struct {
	// Seal is the type of the seal: shares or aead. Without the section
	// Norca uses aead, for development only.
	Seal string `yaml:"seal,omitempty" json:"seal,omitempty"`
	// Shares and Threshold are the Shamir parameters of the shares seal:
	// the shares the first rewrap to shares makes (default 5) and how many
	// of them unseal a server (default 3, or shares when that is less).
	Shares    int `yaml:"shares,omitempty" json:"shares,omitempty"`
	Threshold int `yaml:"threshold,omitempty" json:"threshold,omitempty"`
}

// The seal types of the keyring block.
const (
	KeyringSealShares = "shares"
	KeyringSealAEAD   = "aead"

	DefaultKeyringSealShares    = 5
	DefaultKeyringSealThreshold = 3
)

// plannedKeyringSeals are the seal types Norca reserves and refuses as not
// implemented yet.
var plannedKeyringSeals = []string{"awskms", "gcpckms", "scwkms", "transit"}

// Empty reports whether the block sets nothing: no block is written then.
func (k *KeyringConfig) Empty() bool {
	return k == nil || (k.Seal == "" && k.Shares == 0 && k.Threshold == 0)
}

// validateKeyring mirrors the checks of the Norca server, which refuses to
// start with an invalid keyring block.
func (p *DeploymentPlan) validateKeyring() error {
	k := p.Keyring
	if k.Empty() {
		return nil
	}
	switch k.Seal {
	case KeyringSealShares:
		shares, threshold := k.Shares, k.Threshold
		if shares == 0 {
			shares = DefaultKeyringSealShares
		}
		if threshold == 0 {
			threshold = min(DefaultKeyringSealThreshold, shares)
		}
		if shares < 2 || shares > 255 {
			return fmt.Errorf("keyring.shares must be between 2 and 255, not %d", shares)
		}
		if threshold < 2 || threshold > shares {
			return fmt.Errorf("keyring.threshold must be between 2 and shares (%d), not %d", shares, threshold)
		}
	case KeyringSealAEAD:
		if k.Shares != 0 || k.Threshold != 0 {
			return fmt.Errorf("keyring: the aead seal has no shares or threshold")
		}
	case "":
		return fmt.Errorf("keyring.seal is required: shares (or aead for development)")
	default:
		if slices.Contains(plannedKeyringSeals, k.Seal) {
			return fmt.Errorf("keyring.seal %q is not implemented yet in Norca: use shares (or aead for development)", k.Seal)
		}
		return fmt.Errorf("keyring.seal %q must be shares or aead", k.Seal)
	}
	return nil
}

// keyringWarning names what the shares seal means for an apply: the
// servers it restarts are sealed, and the steps after the cluster is up
// write Variables and secrets, which a sealed leader refuses.
func (p *DeploymentPlan) keyringWarning() string {
	if p.Keyring == nil || p.Keyring.Seal != KeyringSealShares {
		return ""
	}
	return "keyring: with the shares seal every server that apply starts or restarts is sealed until its share holders " +
		"unseal it (norca operator unseal); a new region stays uninitialized until norca operator keyring rewrap -to shares. " +
		"The steps after the cluster is up (secrets, namespaces with Variables, node_scaling, rigger, workbook) fail while the leader is sealed"
}
