// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing/fstest"
)

// rootLayer is the layer of the workbook's own directory, always the last.
const rootLayer = "."

// LoadAt reads the workbook whose root (its manifest) is the directory dir of
// repo, with the layers its manifest names: they are directories of repo,
// relative to dir, and one that leaves repo is outside the repository. The
// loader reads the merged view (LayeredFS), so a layer only contributes
// files. Load is LoadAt of the root of a file system.
func LoadAt(repo fs.FS, dir string) (*Tree, error) {
	if !fs.ValidPath(dir) {
		return nil, fmt.Errorf("the workbook %q is no directory below the root of its repository", dir)
	}

	root := repo
	if dir != rootLayer {
		sub, err := fs.Sub(repo, dir)
		if err != nil {
			return nil, err
		}

		root = sub
	}

	// A manifest that is not read is left to load, which reports the paths
	// first, as it does for every workbook.
	m, err := LoadManifest(root)
	if err != nil || len(m.Layers) == 0 {
		return load(root)
	}

	merged, warnings, err := LayeredFS(repo, dir, m.Layers)
	if err != nil {
		return nil, err
	}

	t, err := load(merged)
	if t != nil {
		t.Warnings = append(warnings, t.Warnings...)
	}

	return t, err
}

// LayeredFS merges the layers of the workbook in the directory rootDir of
// root into one view: the files of each layer, a later layer winning per
// path. layers are the manifest's, relative to rootDir; the last is ".",
// rootDir itself. A layer contributes files only: one with a manifest or an
// _ignore.hcl at its root is refused. Two paths of two layers that differ only
// by case are refused, as walk refuses them in one directory, and so is a
// path that is a file in one layer and a directory in another. Directories
// whose names start with . are left out (walk leaves them out too); a
// symbolic link stays a link, which walk refuses. The warnings name the
// layers without files.
func LayeredFS(root fs.FS, rootDir string, layers []string) (fs.FS, []string, error) {
	if err := checkLayers(layers); err != nil {
		return nil, nil, err
	}

	dirs, err := layerDirs(rootDir, layers)
	if err != nil {
		return nil, nil, err
	}

	l := &layering{root: root, merged: fstest.MapFS{}, from: map[string]string{}, lower: map[string]string{}}

	var warnings []string

	for i, layer := range layers {
		n, err := l.add(layer, dirs[i], i == len(layers)-1)
		switch {
		case err != nil:
			l.errs = append(l.errs, err)
		case n == 0 && layer != rootLayer:
			warnings = append(warnings, fmt.Sprintf("layers: %s has no files", layer))
		}
	}

	if err := errors.Join(l.errs...); err != nil {
		return nil, nil, err
	}

	return l.merged, warnings, nil
}

// layering is the merge of the layers of a workbook under way.
type layering struct {
	root   fs.FS
	merged fstest.MapFS
	// from is the layer each merged path came from; lower the merged path
	// of each path in lower case.
	from  map[string]string
	lower map[string]string
	errs  []error
}

// add merges the layer at dir of the root (the layer as the manifest names
// it) and returns how many files it has.
func (l *layering) add(layer, dir string, isRoot bool) (int, error) {
	info, err := fs.Stat(l.root, dir)
	if err != nil || !info.IsDir() {
		return 0, fmt.Errorf("layers: %s is not a directory", layer)
	}

	if !isRoot {
		if err := ownsNoRootFile(l.root, layer, dir); err != nil {
			return 0, err
		}
	}

	files := 0

	err = fs.WalkDir(l.root, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if p == dir {
			return nil
		}

		rel := p
		if dir != rootLayer {
			rel = strings.TrimPrefix(p, dir+"/")
		}

		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return fs.SkipDir
			}

			return nil
		}

		if !d.IsDir() {
			files++
		}

		l.merge(layer, p, rel, d)

		return nil
	})

	return files, err
}

// merge adds the file or directory p of a layer at rel, the path in the
// merged view.
func (l *layering) merge(layer, p, rel string, d fs.DirEntry) {
	key := strings.ToLower(rel)
	if other, ok := l.lower[key]; ok && other != rel && l.from[other] != layer {
		// The walk of the merged view refuses two paths of one layer.
		l.errs = append(l.errs, fmt.Errorf("%s (layer %s) and %s (layer %s) differ only by case", other, l.from[other], rel, layer))

		return
	}

	if prev, ok := l.merged[rel]; ok && prev.Mode.IsDir() != d.IsDir() {
		l.errs = append(l.errs, fmt.Errorf("%s is %s in the layer %s and %s in the layer %s", rel, fileOrDir(prev.Mode.IsDir()), l.from[rel], fileOrDir(d.IsDir()), layer))

		return
	}

	l.lower[key], l.from[rel] = rel, layer

	switch {
	case d.IsDir():
		l.merged[rel] = &fstest.MapFile{Mode: fs.ModeDir | 0o755}
	case d.Type()&fs.ModeSymlink != 0:
		// Kept as a link with no target: walk refuses it before any read.
		l.merged[rel] = &fstest.MapFile{Mode: fs.ModeSymlink}
	default:
		data, err := fs.ReadFile(l.root, p)
		if err != nil {
			l.errs = append(l.errs, fmt.Errorf("layers: %s: %w", layer, err))

			return
		}

		l.merged[rel] = &fstest.MapFile{Data: data, Mode: 0o644}
	}
}

// fileOrDir says what a path of a layer is.
func fileOrDir(dir bool) string {
	if dir {
		return "a directory"
	}

	return "a file"
}

// ownsNoRootFile refuses a manifest or an _ignore.hcl at the root of a layer
// that is not the workbook's own directory: merged, it would stand for the
// root's.
func ownsNoRootFile(root fs.FS, layer, dir string) error {
	for _, name := range []string{manifestHCL, manifestYAML, manifestYML} {
		if _, err := fs.Stat(root, path.Join(dir, name)); err == nil {
			return fmt.Errorf("%s: a layer holds no %s; only the manifest of the root counts", layer, name)
		}
	}

	if _, err := fs.Stat(root, path.Join(dir, ignoreFile)); err == nil {
		return fmt.Errorf("%s/%s: %s is read only in the root directory", layer, ignoreFile, ignoreFile)
	}

	return nil
}

// checkLayers checks the layers of a manifest: paths relative to the
// workbook, written with /, each once, the root directory (".") last.
func checkLayers(layers []string) error {
	if len(layers) == 0 {
		return nil
	}

	var errs []error

	seen := map[string]bool{}

	for i, layer := range layers {
		if !relativePath(layer) {
			errs = append(errs, fmt.Errorf("layers: %q is no path relative to the workbook, written with /", layer))

			continue
		}

		clean := path.Clean(layer)
		if (clean == rootLayer) != (i == len(layers)-1) {
			errs = append(errs, fmt.Errorf("layers: the last layer is %q, the directory of the workbook itself", rootLayer))

			continue
		}

		if seen[clean] {
			errs = append(errs, fmt.Errorf("layers: %s is named twice", layer))
		}

		seen[clean] = true
	}

	return errors.Join(errs...)
}

// relativePath reports whether p is a relative path written with /: not
// empty, no \, not absolute, no drive letter.
func relativePath(p string) bool {
	return p != "" && !strings.Contains(p, `\`) && !path.IsAbs(p) && filepath.VolumeName(p) == "" &&
		!(len(p) >= 2 && p[1] == ':')
}

// layerDirs are the directories of the layers in the repository: each is
// relative to rootDir, and one that leaves the repository is refused.
func layerDirs(rootDir string, layers []string) ([]string, error) {
	dirs := make([]string, 0, len(layers))

	var errs []error

	for _, layer := range layers {
		dir := path.Join(rootDir, layer)
		if dir == ".." || strings.HasPrefix(dir, "../") {
			errs = append(errs, fmt.Errorf("layers: %s is outside the repository", layer))

			continue
		}

		dirs = append(dirs, dir)
	}

	return dirs, errors.Join(errs...)
}

// LayerDirs names the directories of the repository, besides the subpath,
// that the fetched workbook at subpath takes (gitops.TreeLayers): those of
// the layers of its manifest, with their paths in the repository. None when
// the manifest has no layers, or is not read: the run then reports it. A
// layer outside the repository is an error.
func (a *BindingApplier) LayerDirs(subpath string, files map[string][]byte) ([]string, error) {
	fsys := fstest.MapFS{}
	for _, name := range []string{manifestHCL, manifestYAML, manifestYML} {
		if data, ok := files[name]; ok {
			fsys[name] = &fstest.MapFile{Data: data}
		}
	}

	// A manifest that is not read fails the run when the tree is loaded,
	// with the other errors of the tree.
	m, merr := LoadManifest(fsys)
	if merr != nil || len(m.Layers) == 0 {
		return nil, nil //nolint:nilerr // the load of the tree reports the manifest
	}

	dirs, err := layerDirs(cleanDir(subpath), m.Layers)
	if err != nil {
		return nil, err
	}

	// The root is the subpath, which is fetched already.
	return dirs[:len(dirs)-1], nil
}

// cleanDir is a directory below the root of a repository in the form of an
// fs.FS: "." for the root.
func cleanDir(dir string) string {
	dir = strings.Trim(path.Clean("/"+dir), "/")
	if dir == "" {
		return rootLayer
	}

	return dir
}

// LocalRoot is the directory the layers of the local workbook at dir stay
// in, and the path of the workbook below it, written with /: the nearest
// directory at or above dir that holds .git, the root of its checkout, as a
// binding fetches the repository; else the current directory when dir is
// below it; else dir itself, whose workbook then has no layer outside it.
func LocalRoot(dir string) (root, rel string, err error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", "", err
	}

	for d := abs; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return d, below(d, abs), nil
		}

		if filepath.Dir(d) == d {
			break
		}
	}

	if wd, err := os.Getwd(); err == nil {
		if r := below(wd, abs); r != "" {
			return wd, r, nil
		}
	}

	return abs, rootLayer, nil
}

// LocalRootIn is LocalRoot for the workbook at dir of a node plan whose
// directory is base: its layers stay in base, the directory of the plan.
// A workbook outside base has no layer outside itself.
func LocalRootIn(base, dir string) (root, rel string) {
	absBase, errBase := filepath.Abs(base)
	absDir, errDir := filepath.Abs(dir)

	if errBase == nil && errDir == nil {
		if r := below(absBase, absDir); r != "" {
			return absBase, r
		}
	}

	return dir, rootLayer
}

// below is the path of target below root, written with /; "" when target
// is not at or below root.
func below(root, target string) string {
	r, err := filepath.Rel(root, target)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) || filepath.IsAbs(r) {
		return ""
	}

	return filepath.ToSlash(r)
}
