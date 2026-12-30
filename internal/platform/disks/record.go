// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package disks

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// RecordPath is the record of the file systems on a node.
const RecordPath = config.DeployerDir + "/storage"

// Entry is a file system in a record. A record is on the node and in the list
// of installed nodes beside the plan, because each of the two can be lost.
type Entry struct {
	Name       string `json:"name"`
	Device     string `json:"device"`
	UUID       string `json:"uuid"`
	Filesystem string `json:"filesystem"`
	Mount      string `json:"mount"`
	// Formatted: the file system is on the disk. It is false from the moment
	// when the deployer chose the UUID until the format succeeded. From then on
	// a disk without this file system is never formatted for the entry.
	Formatted bool `json:"formatted,omitempty"`
	// Adopted: somebody else made the file system.
	Adopted bool `json:"adopted,omitempty"`
}

// Record is the record on a node.
type Record struct {
	Entries []Entry `json:"entries"`
}

// ReadRecord reads the record of a node, an empty one if it has none.
func ReadRecord(conn connector.Connector) (*Record, error) {
	fail := func(err error) (*Record, error) {
		return nil, fmt.Errorf("the record of the file systems %s cannot be read: %w", RecordPath, err)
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
	for _, e := range rec.Entries {
		if err == nil && (e.Name == "" || e.UUID == "" || e.Mount == "") {
			err = errors.New("an entry has no name, UUID or mount")
		}
	}
	if err != nil {
		return fail(fmt.Errorf("%w. It says which disks were formatted. If you delete it, "+
			"the deployer knows them only by its list of installed nodes, and without that it asks for adopt: true", err))
	}
	return rec, nil
}

// Step writes the record.
func (r *Record) Step() step.Step {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		panic(fmt.Sprintf("the record of the file systems: %v", err)) // strings and booleans always marshal
	}
	return step.Step{
		Name:  "storage record",
		Dirs:  []step.Dir{{Path: path.Dir(RecordPath), Mode: 0o700}},
		Files: []step.File{{Path: RecordPath, Mode: 0o600, Content: append(data, '\n')}},
	}
}

// Find is the entry of a name, nil for none.
func Find(entries []Entry, name string) *Entry {
	if i := slices.IndexFunc(entries, func(e Entry) bool { return e.Name == name }); i >= 0 {
		return &entries[i]
	}
	return nil
}

// Put sets an entry. Others with its UUID or its directory go: they are about
// the same file system, or about one that is gone from there.
func Put(entries []Entry, e Entry) []Entry {
	res := slices.DeleteFunc(slices.Clone(entries), func(o Entry) bool {
		return o.Name != e.Name && (o.UUID == e.UUID || o.Mount == e.Mount)
	})
	if have := Find(res, e.Name); have != nil {
		*have = e
		return res
	}
	return append(res, e)
}

// Merge joins the record of a node with the one beside the plan. What only one
// of them has counts. conflicts are the names for which they have different
// file systems.
func Merge(node, local []Entry) (merged []Entry, conflicts map[string][2]Entry) {
	merged = slices.Clone(node)
	conflicts = map[string][2]Entry{}
	for _, l := range local {
		n := Find(merged, l.Name)
		switch {
		case n == nil:
			merged = append(merged, l)
		case n.UUID == l.UUID:
			n.Formatted = n.Formatted || l.Formatted
			n.Adopted = n.Adopted || l.Adopted
		default:
			conflicts[l.Name] = [2]Entry{*n, l}
		}
	}
	return merged, conflicts
}
