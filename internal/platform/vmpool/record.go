// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package vmpool

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// RecordPath is the record of the pools that the last apply gave a node. A plan does
// not say which pools an earlier one had, and nobody else knows that a directory was
// a mount.
const RecordPath = config.DeployerDir + "/vm-pools"

// Entry is a pool in the record.
type Entry struct {
	config.VMPool
	// Mount is the place of the file system of the pool.
	Mount string `json:"mount"`
	// Used: the driver had the pool at the last apply.
	Used bool `json:"used,omitempty"`
}

// Record is the record on a node.
type Record struct {
	Pools []Entry `json:"pools"`
}

// ReadRecord reads the record of a node, an empty one if it has none.
func ReadRecord(conn connector.Connector) (*Record, error) {
	fail := func(err error) (*Record, error) {
		return nil, fmt.Errorf("the record of the VM pools %s cannot be read: %w", RecordPath, err)
	}
	ok, err := conn.FileExists(RecordPath)
	if err != nil {
		return fail(err)
	}
	rec := &Record{}
	if !ok {
		return rec, nil
	}
	data, err := conn.ReadFile(RecordPath)
	if err != nil {
		return fail(err)
	}
	err = json.Unmarshal(data, rec)
	for _, e := range rec.Pools {
		if err == nil && (e.Name == "" || e.Path == "" || e.Mount == "") {
			err = errors.New("a pool has no name, path or mount")
		}
	}
	if err != nil {
		return fail(fmt.Errorf("%w. It says which pools the node has. If all file systems of the pools are mounted, delete it, and the next apply writes it again", err))
	}
	return rec, nil
}

// At finds the pool at a path, nil without one.
func (r *Record) At(path string) *Entry {
	for i := range r.Pools {
		if r.Pools[i].Path == path {
			return &r.Pools[i]
		}
	}
	return nil
}

// Text is the record as it is on the node.
func (r *Record) Text() string {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		panic(fmt.Sprintf("the record of the VM pools: %v", err)) // texts and finite numbers always marshal
	}
	return string(data) + "\n"
}
