// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// ignoreFile lists paths of the (layered) workbook that are left out: the
// way a region drops a file of the fleet. Only the root directory holds it.
const ignoreFile = "_ignore.hcl"

// ignoreList is the content of _ignore.hcl.
type ignoreList struct {
	// Paths are paths below the root of the workbook: a file, or a
	// directory ending in /, which drops everything below it. No globs.
	Paths []string `yaml:"paths"`
}

// ignoreSet is the content of _ignore.hcl as a walk applies it: what each
// entry matched. A nil set leaves nothing out.
type ignoreSet struct {
	entries []string
	matched []bool
	// isDir marks an exact entry that names a directory, for its warning.
	isDir []bool
}

// readIgnore reads _ignore.hcl at the root of fsys; nil when there is none.
// It is read before the paths of the workbook are walked: a path it leaves
// out is not checked, so a file of the fleet that a region leaves out can't
// fail the region.
func readIgnore(fsys fs.FS) (*ignoreSet, error) {
	info, err := fs.Lstat(fsys, ignoreFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	case info.Mode()&fs.ModeSymlink != 0:
		return nil, fmt.Errorf("%s: a symbolic link (the workbook has none)", ignoreFile)
	}

	data, err := fs.ReadFile(fsys, ignoreFile)
	if err != nil {
		return nil, err
	}

	var list ignoreList
	if err := config.DecodeInto(data, config.FormatHCL, &list); err != nil {
		return nil, fmt.Errorf("%s: %w", ignoreFile, err)
	}

	if err := checkIgnored(list.Paths); err != nil {
		return nil, err
	}

	return &ignoreSet{entries: list.Paths, matched: make([]bool, len(list.Paths)), isDir: make([]bool, len(list.Paths))}, nil
}

// drops reports whether the path p of the workbook (a directory when dir)
// is left out: a file an entry names, or a directory an entry ending in /
// names, or one below it. An object of a file left out that was applied is
// one of a removed file: the plan deletes it with --prune and otherwise
// leaves it over.
func (s *ignoreSet) drops(p string, dir bool) bool {
	if s == nil {
		return false
	}

	drop := false

	for i, entry := range s.entries {
		switch {
		case strings.HasSuffix(entry, "/") && (strings.HasPrefix(p, entry) || dir && p+"/" == entry):
			s.matched[i], drop = true, true
		case p == entry && !dir:
			s.matched[i], drop = true, true
		case p == entry:
			s.isDir[i] = true
		}
	}

	return drop
}

// list is the entries; nil for a nil set.
func (s *ignoreSet) list() []string {
	if s == nil {
		return nil
	}

	return s.entries
}

// ignoredBy reports whether an entry of _ignore.hcl (entries) leaves the file
// p of the workbook out.
func ignoredBy(entries []string, p string) bool {
	return slices.ContainsFunc(entries, func(e string) bool {
		return p == e || strings.HasSuffix(e, "/") && strings.HasPrefix(p, e)
	})
}

// warnings name the entries that matched no path.
func (s *ignoreSet) warnings() []string {
	if s == nil {
		return nil
	}

	var warnings []string

	for i, entry := range s.entries {
		if s.matched[i] {
			continue
		}

		w := fmt.Sprintf("%s: %s is in no layer", ignoreFile, entry)
		if s.isDir[i] {
			w += "; it is a directory: " + entry + "/"
		}

		warnings = append(warnings, w)
	}

	return warnings
}

// checkIgnored checks the entries of _ignore.hcl: paths below the root
// written with /, each once, no globs, never the manifest.
func checkIgnored(entries []string) error {
	var errs []error

	seen := map[string]bool{}

	for _, entry := range entries {
		elements := strings.Split(strings.TrimSuffix(entry, "/"), "/")

		switch {
		case strings.ContainsAny(entry, "*?["):
			errs = append(errs, fmt.Errorf("%s: %q: an exact path or a directory ending in /, no globs", ignoreFile, entry))
		case !relativePath(entry) || slices.ContainsFunc(elements, func(e string) bool { return e == "" || e == "." || e == ".." }):
			errs = append(errs, fmt.Errorf("%s: %q: a path below the root of the workbook", ignoreFile, entry))
		case slices.Contains([]string{manifestHCL, manifestYAML, manifestYML}, entry):
			errs = append(errs, fmt.Errorf("%s: %q: the manifest is never ignored", ignoreFile, entry))
		case seen[entry]:
			errs = append(errs, fmt.Errorf("%s: %q is named twice", ignoreFile, entry))
		}

		seen[entry] = true
	}

	return errors.Join(errs...)
}
