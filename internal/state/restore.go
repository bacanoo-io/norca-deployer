// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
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
	// Paused are the GitOps bindings that the restore paused, as its report names them.
	Paused []string `json:"paused_bindings,omitempty"`
}

// RestorePath is the file of a restore that is not over.
func (s *Store) RestorePath(region string) string { return s.Path("restore-" + region + ".json") }

// RestoreDir is the directory of its copy of the backup.
func (s *Store) RestoreDir(region string) string { return s.Path("restore-" + region) }

// AfterRestorePath is the file with the ID of a restore of the region that came to its end. It
// stays until an apply ran the Rigger stack of the plan again.
func (s *Store) AfterRestorePath(region string) string { return s.Path("after-restore-" + region) }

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

// EndRestore ends a restore: it goes, with its copy of the backup, and its ID stays in
// AfterRestorePath. Each part can be done again.
func (s *Store) EndRestore(r *Restore) error {
	if s.readOnly {
		return ErrReadOnly
	}
	err := writeFileAtomic(s.AfterRestorePath(r.Region), []byte(r.ID+"\n"))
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

// ForgetEndedRestore removes AfterRestorePath: an apply did again what waited after the restore.
func (s *Store) ForgetEndedRestore(region string) error {
	if s.readOnly {
		return ErrReadOnly
	}
	if err := os.Remove(s.AfterRestorePath(region)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("the restore that ended last: %w", err)
	}
	return nil
}

// EndedRestore is the ID in AfterRestorePath, "" without the file.
func (s *Store) EndedRestore(region string) (string, error) {
	data, err := ReadFile(s.AfterRestorePath(region))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("the restore that ended last: %w", err)
	}
	return strings.TrimSpace(string(data)), nil
}
