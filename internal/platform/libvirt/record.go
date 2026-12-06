// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"encoding/json"
	"fmt"
	"path"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
)

// RecordPath is the record of what the deployer did for libvirt on a node:
// the removal undoes only what it names.
const RecordPath = "/var/lib/norca-deployer/libvirt"

// Record is what the deployer wrote, set, added and enabled for libvirt on
// a node. It is written before each change it names, so that an apply that
// stops halfway leaves a record of what may have changed.
type Record struct {
	// Files are the files the deployer wrote (certificates, keys).
	Files []string `json:"files,omitempty"`
	// Adopted are CA copies (CACopyPaths) the deployer found on the node
	// with the content it would write, and did not write. They may be the
	// operator's: removal never deletes an adopted path.
	Adopted []string `json:"adopted,omitempty"`
	// Keys are the configuration keys it set, with what they were before.
	Keys []RecordedKey `json:"keys,omitempty"`
	// Tokens are the tokens it added to option strings.
	Tokens []RecordedToken `json:"tokens,omitempty"`
	// Units are the units or services it enabled.
	Units []string `json:"units,omitempty"`
	// CRB: the deployer enabled the CRB repository (it never disables one
	// it did not enable).
	CRB bool `json:"crb,omitempty"`
	// TLS: the deployer set up the TLS listener of live migration.
	TLS bool `json:"tls,omitempty"`
	// Peers are the migration addresses of the other VM hosts (by
	// config.NodeKey) the firewall of this node allows: the last known
	// address of a peer that an apply cannot reach.
	Peers map[string]string `json:"peers,omitempty"`
	// Address is the node's own migration address and Ports QEMU's
	// migration port range (min, max), as the last apply with migration
	// set them up: while a removal waits for a running migration, the
	// firewall keeps the rules of the node from them.
	Address string `json:"address,omitempty"`
	Ports   []int  `json:"ports,omitempty"`
	// CIDRs are migration.cidrs of that apply: the sources of the node's
	// rules then, kept instead of the peers' addresses.
	CIDRs []string `json:"cidrs,omitempty"`
}

// RecordedKey is a configuration key line the deployer wrote. Written is
// the line as the deployer wrote it. HadActive says the file had the key
// active: Previous is then the whole original line, put back verbatim on
// removal; otherwise the line was appended and removal deletes it. A line
// that no longer reads Written was changed by the operator and stays.
type RecordedKey struct {
	File      string `json:"file"`
	Key       string `json:"key"`
	HadActive bool   `json:"had_active,omitempty"`
	Previous  string `json:"previous,omitempty"`
	Written   string `json:"written"`
}

// RecordedToken is a token the deployer added to the option string of a key
// (--listen in LIBVIRTD_OPTS). Previous is the whole original line, put back
// verbatim on removal; empty means the deployer appended the line, and
// removal deletes it (an operator's own LIBVIRTD_OPTS="" line is never
// empty text, so the two cannot be mistaken). Written is the line as the
// deployer wrote it; a line that no longer reads Written stays.
type RecordedToken struct {
	File     string `json:"file"`
	Key      string `json:"key"`
	Token    string `json:"token"`
	Previous string `json:"previous,omitempty"`
	Written  string `json:"written"`
}

// ReadRecord reads the record of a node: an empty record and false when
// the node has none.
func ReadRecord(conn connector.Connector) (*Record, bool, error) {
	ok, err := conn.FileExists(RecordPath)
	if err != nil {
		return nil, false, fmt.Errorf("libvirt record %s: %w", RecordPath, err)
	}
	if !ok {
		return &Record{}, false, nil
	}
	data, err := conn.ReadFile(RecordPath)
	if err != nil {
		return nil, false, fmt.Errorf("libvirt record %s: %w", RecordPath, err)
	}
	var rec Record
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, false, fmt.Errorf("libvirt record %s: %w", RecordPath, err)
	}
	return &rec, true, nil
}

// Step writes the record (root, 0600).
func (r *Record) Step() step.Step {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		// A struct of strings and booleans always marshals.
		panic(fmt.Sprintf("libvirt record: %v", err))
	}
	return step.Step{
		Name:  "libvirt record",
		Dirs:  []step.Dir{{Path: path.Dir(RecordPath), Mode: 0o700}},
		Files: []step.File{{Path: RecordPath, Mode: 0o600, Content: append(data, '\n')}},
	}
}
