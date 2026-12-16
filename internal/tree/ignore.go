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

// applyIgnore leaves out the paths _ignore.hcl at the root of fsys lists
// and warns of an entry that matches no path. An object of an ignored file
// that was applied is then one of a removed file: the plan deletes it with
// --prune and otherwise leaves it over.
func applyIgnore(fsys fs.FS, paths []string) ([]string, []string, error) {
	data, err := fs.ReadFile(fsys, ignoreFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return paths, nil, nil
	case err != nil:
		return nil, nil, err
	}

	var list ignoreList
	if err := config.DecodeInto(data, config.FormatHCL, &list); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", ignoreFile, err)
	}

	if err := checkIgnored(list.Paths); err != nil {
		return nil, nil, err
	}

	matched := make([]bool, len(list.Paths))
	kept := make([]string, 0, len(paths))

	for _, p := range paths {
		drop := false

		for i, entry := range list.Paths {
			if p == entry || (strings.HasSuffix(entry, "/") && strings.HasPrefix(p, entry)) {
				matched[i], drop = true, true
			}
		}

		if !drop {
			kept = append(kept, p)
		}
	}

	var warnings []string

	for i, entry := range list.Paths {
		if matched[i] {
			continue
		}

		w := fmt.Sprintf("%s: %s is in no layer", ignoreFile, entry)
		if slices.ContainsFunc(paths, func(p string) bool { return strings.HasPrefix(p, entry+"/") }) {
			w += "; it is a directory: " + entry + "/"
		}

		warnings = append(warnings, w)
	}

	return kept, warnings, nil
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
