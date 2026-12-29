// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
)

// planSources are the files that a plan was made of.
type planSources struct {
	// file is the plan, "" for one that came from memory.
	file string
	// digests are those of all the files, by their path.
	digests map[string][sha256.Size]byte
}

func (s *planSources) add(path string, data []byte) {
	if s.digests == nil {
		s.digests = map[string][sha256.Size]byte{}
	}
	s.digests[path] = sha256.Sum256(data)
}

// SourceChanged says whether the files that the plan was made of are others now than when
// it was loaded: the plan, and in its inventory directory the files that it reads. The
// files that the plan only names, such as scripts and keys, do not count. An error says
// that one of them cannot be read, so that nobody knows.
func (p *DeploymentPlan) SourceChanged() (bool, error) {
	if p.sources.file == "" {
		return false, nil
	}
	paths := []string{p.sources.file}
	if p.Inventory.Dir != "" {
		r := &inventoryReader{plan: p, dir: p.Inventory.Dir}
		for _, at := range []string{"", cmp.Or(p.Metadata.Region, defaultRegion)} {
			names, _, err := r.list(at)
			if errors.Is(err, fs.ErrNotExist) {
				return true, nil
			}
			if err != nil {
				return false, fmt.Errorf("inventory: %w", err)
			}
			for _, name := range names {
				paths = append(paths, r.path(filepath.Join(at, name)))
			}
		}
	}
	var now planSources
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return true, nil
		}
		if err != nil {
			return false, fmt.Errorf("the plan cannot be read: %w", err)
		}
		now.add(path, data)
	}
	return !maps.Equal(now.digests, p.sources.digests), nil
}
