// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

// Restore is a restore of the region from a backup that did not come to its end. It has no secret.
type Restore struct {
	// ID is also in the file with which the first server says that its port is closed.
	ID     string `json:"id"`
	Region string `json:"region"`
	// StartedAt is when the user agreed to the restore.
	StartedAt time.Time `json:"started_at"`

	Backup      string    `json:"backup"` // its ID
	BackupTime  time.Time `json:"backup_time"`
	BackupIndex uint64    `json:"backup_index"` // the Raft index of its state

	// First is the server that gets the backup, by config.NodeKey.
	First string `json:"first_server"`
	// Begun is the last step that began and Done the last one that ended. A step that began can
	// have done its work, or a part of it.
	Begun int `json:"begun"`
	Done  int `json:"done"`

	// Accessor is the accessor of the management token in the ACLs of the empty server. The same
	// token has another one in the backup, so it tells the two states apart.
	Accessor string `json:"bootstrap_accessor,omitempty"`
	// TokenSource says where the management token came from.
	TokenSource string `json:"token_source,omitempty"`
	// Warnings are those of the norca program when it restored the backup.
	Warnings []string `json:"warnings,omitempty"`
	// Repeated: the backup goes into the first server once more, because a part of it did not the
	// first time. There is no third time for this reason.
	Repeated bool `json:"repeated,omitempty"`
	// Paused are the GitOps bindings that the restore paused, as its report names them.
	Paused []string `json:"paused_bindings,omitempty"`
}

// RestorePath is the file of a restore that is not over.
func (s *Store) RestorePath(region string) string { return s.Path("restore-" + region + ".json") }

// RestoreDir is the directory of its copy of the backup.
func (s *Store) RestoreDir(region string) string { return s.Path("restore-" + region) }

// LoadRestore reads the restore of a region that is not over, nil when there is none.
func (s *Store) LoadRestore(region string) (*Restore, error) {
	path := s.RestorePath(region)
	data, err := ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	res := &Restore{}
	if err == nil {
		err = json.Unmarshal(data, res)
	}
	if err == nil && (res.ID == "" || res.Region != region || res.Backup == "" || res.First == "" || res.Done < 1) {
		err = errors.New("a part of it is missing")
	}
	if err != nil {
		return nil, fmt.Errorf("the restore that is not over (%s): %w", path, err)
	}
	return res, nil
}

// SaveRestore writes the restore that is not over.
func (s *Store) SaveRestore(r *Restore) error {
	if s.readOnly {
		return ErrReadOnly
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err == nil {
		err = writeFileAtomic(s.RestorePath(r.Region), append(data, '\n'))
	}
	if err != nil {
		return fmt.Errorf("the step of the restore is not kept: %w", err)
	}
	return nil
}

// EndRestore ends a restore: it goes, with its copy of the backup, and its ID stays in the list of
// the installed nodes. Each part can be done again.
func (s *Store) EndRestore(r *Restore) error {
	if s.readOnly {
		return ErrReadOnly
	}
	inst, err := s.LoadInstalled(r.Region)
	if err == nil {
		inst.EndedRestore = r.ID
		err = s.SaveInstalled(inst)
	}
	if err == nil {
		err = os.RemoveAll(s.RestoreDir(r.Region))
	}
	if err == nil {
		err = os.Remove(s.RestorePath(r.Region))
	}
	if err != nil {
		return fmt.Errorf("the end of the restore is not kept: %w", err)
	}
	return nil
}

// EndedRestore is the ID of the last restore of the region that came to its end in this
// directory, "" without one. A server whose port it left closed is no server of a restore that runs.
func (s *Store) EndedRestore(region string) (string, error) {
	inst, err := s.LoadInstalled(region)
	if err != nil {
		return "", fmt.Errorf("the restore that ended last: %w", err)
	}
	return inst.EndedRestore, nil
}
