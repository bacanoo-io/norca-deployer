// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"
)

// AfterRestorePath is the file with the ID of a restore of the region that came to its end. It
// stays until the last stage of an apply ran again.
func (s *Store) AfterRestorePath(region string) string { return s.Path("after-restore-" + region) }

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
