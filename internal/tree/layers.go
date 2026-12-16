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
	"runtime"
	"slices"
	"strings"
	"testing/fstest"
)

// rootLayer is the layer of the workbook's own directory, always the last.
const rootLayer = "."

// The boundaries a layer can't leave, as its error names them.
const (
	boundRepository  = "the repository"
	boundWorkbook    = "the workbook directory; run inside a Git checkout to use layers above it"
	boundPlan        = "the directory of the plan"
	boundOutsidePlan = "the workbook directory, which is outside the directory of the plan"
)

// LoadAt reads the workbook whose root (its manifest) is the directory dir of
// repo, with the layers its manifest names: they are directories of repo,
// relative to dir, and one that leaves repo is outside the repository. The
// loader reads the merged view (LayeredFS), so a layer only contributes
// files. Load is LoadAt of the root of a file system.
func LoadAt(repo fs.FS, dir string) (*Tree, error) {
	return loadAt(repo, dir, boundRepository)
}

// LoadLocal reads the workbook in the local directory dir. Its layers stay
// in its Git checkout (LocalRoot), as a binding's stay in the fetched
// repository; outside a checkout, in dir itself. The directory is opened as
// an os.Root, so that no link leads a read out of it.
func LoadLocal(dir string) (*Tree, error) {
	repo, rel, bound, err := LocalRoot(dir)
	if err != nil {
		return nil, err
	}

	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	return loadAt(root.FS(), rel, bound)
}

// loadAt is LoadAt whose layers can't leave bound.
func loadAt(repo fs.FS, dir, bound string) (*Tree, error) {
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

	merged, warnings, ign, err := layeredFS(repo, dir, m.Layers, bound)
	if err != nil {
		return nil, err
	}

	t, err := load(merged)
	if t != nil {
		t.Warnings = append(warnings, t.Warnings...)
		t.ignored = ign.list()
	}

	return t, err
}

// LayeredFS merges the layers of the workbook in the directory rootDir of
// root into one view: the files of each layer, a later layer winning per
// path. layers are the manifest's, relative to rootDir; the last is ".",
// rootDir itself.
//
// The _ignore.hcl of rootDir applies first: what it leaves out is neither
// merged nor checked, so a file of the fleet a region leaves out can't fail
// the region. A layer contributes files only: one with a manifest or an
// _ignore.hcl at its root is refused, and so is a layer whose path in root
// is or passes a symbolic link. Two paths of two layers that differ only by
// case are refused, as walk refuses them in one directory, and so is a path
// that is a file in one layer and a directory in another; drafts (names that
// start with _) are not checked, as walk does not check them, and of those
// the later layer wins. Directories whose names start with . are left out
// (walk leaves them out too); a symbolic link inside a layer stays a link,
// which walk refuses. The warnings name the layers without files and the
// entries of _ignore.hcl that matched nothing.
func LayeredFS(root fs.FS, rootDir string, layers []string) (fs.FS, []string, error) {
	merged, warnings, _, err := layeredFS(root, rootDir, layers, boundRepository)

	return merged, warnings, err
}

// layeredFS is LayeredFS whose layers can't leave bound; it returns the
// _ignore.hcl it applied too.
func layeredFS(root fs.FS, rootDir string, layers []string, bound string) (fs.FS, []string, *ignoreSet, error) {
	if err := checkLayers(layers); err != nil {
		return nil, nil, nil, err
	}

	dirs, err := layerDirs(rootDir, layers, bound)
	if err != nil {
		return nil, nil, nil, err
	}

	if err := noLinks(root, rootDir, layers, dirs); err != nil {
		return nil, nil, nil, err
	}

	ownRoot := root
	if rootDir != rootLayer {
		if ownRoot, err = fs.Sub(root, rootDir); err != nil {
			return nil, nil, nil, err
		}
	}

	ign, err := readIgnore(ownRoot)
	if err != nil {
		return nil, nil, nil, err
	}

	l := &layering{root: root, ignore: ign, merged: fstest.MapFS{}, from: map[string]string{}, lower: map[string]string{}}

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
		return nil, nil, nil, err
	}

	return l.merged, append(warnings, ign.warnings()...), ign, nil
}

// TouchedInLayers is TouchedBy of the lower layers of the local workbook at
// dir: changed lists the paths changed below a directory (git diff
// --relative), and each layer's are paths of the workbook. A path that a
// later layer has too, or that _ignore.hcl leaves out, changes nothing of
// the workbook and is not listed. Path is the path relative to dir
// (../../fleet/cluster/...).
func TouchedInLayers(t *Tree, stacks []*Stack, dir string, changed func(dir string) ([]string, error)) ([]Touched, error) {
	layers := t.Manifest.Layers
	if len(layers) < 2 {
		return nil, nil
	}

	var out []Touched

	for i, layer := range layers[:len(layers)-1] {
		paths, err := changed(filepath.Join(dir, filepath.FromSlash(layer)))
		if err != nil {
			return nil, fmt.Errorf("layers: %s: %w", layer, err)
		}

		kept := slices.DeleteFunc(paths, func(p string) bool {
			return ignoredBy(t.ignored, p) || slices.ContainsFunc(layers[i+1:], func(later string) bool {
				_, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(later), filepath.FromSlash(p)))
				return err == nil
			})
		})

		for _, tc := range TouchedBy(t, stacks, kept) {
			tc.Path = path.Join(layer, tc.Path)
			out = append(out, tc)
		}
	}

	return out, nil
}

// isLink reports whether the entry p of fsys, whose fs.Lstat is info, is a
// link: a symbolic link, or an irregular entry that fs.ReadLink reads. On
// Windows a junction is irregular and reads as a link; another reparse
// point (a OneDrive placeholder) is irregular too, but does not read.
func isLink(fsys fs.FS, p string, info fs.FileInfo) bool {
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return true
	case info.Mode()&fs.ModeIrregular != 0:
		_, err := fs.ReadLink(fsys, p)
		return err == nil
	default:
		return false
	}
}

// noLinks refuses a layer whose path in root, from the root down, is or
// passes a symbolic link, or a junction on Windows: through it the layer
// could be any directory of the machine.
func noLinks(root fs.FS, rootDir string, layers, dirs []string) error {
	var errs []error

	for i, dir := range dirs {
		if dir == rootLayer {
			continue
		}

		elements := strings.Split(dir, "/")
		for j := range elements {
			p := strings.Join(elements[:j+1], "/")

			info, err := fs.Lstat(root, p)
			if err != nil {
				// A layer that is not there is not a directory (add).
				break
			}

			if isLink(root, p, info) {
				link := layers[i]
				if p != dir {
					link = relativeTo(rootDir, p)
				}

				errs = append(errs, fmt.Errorf("layers: %s is a symbolic link (the workbook has none)", link))

				break
			}
		}
	}

	return errors.Join(errs...)
}

// relativeTo is the path p of the repository relative to the directory
// dir, both below its root and written with /.
func relativeTo(dir, p string) string {
	from, to := strings.Split(dir, "/"), strings.Split(p, "/")
	if dir == rootLayer {
		from = nil
	}

	common := 0
	for common < len(from) && common < len(to) && from[common] == to[common] {
		common++
	}

	parts := make([]string, 0, len(from)-common+len(to)-common)
	for range from[common:] {
		parts = append(parts, "..")
	}

	return path.Join(append(parts, to[common:]...)...)
}

// layering is the merge of the layers of a workbook under way.
type layering struct {
	root   fs.FS
	ignore *ignoreSet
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

		switch {
		case strings.HasPrefix(d.Name(), "."), l.ignore.drops(rel, d.IsDir()):
			if d.IsDir() {
				return fs.SkipDir
			}

			return nil
		case isRoot && rel == ignoreFile:
			// Read already: it applies to every layer.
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
	draft := draftPath(rel)
	key := strings.ToLower(rel)

	if other, ok := l.lower[key]; ok && !draft && other != rel && l.from[other] != layer {
		// The walk of the merged view refuses two paths of one layer.
		l.errs = append(l.errs, fmt.Errorf("%s (layer %s) and %s (layer %s) differ only by case", other, l.from[other], rel, layer))

		return
	}

	if prev, ok := l.merged[rel]; ok && prev.Mode.IsDir() != d.IsDir() {
		if !draft {
			l.errs = append(l.errs, fmt.Errorf("%s is %s in the layer %s and %s in the layer %s", rel, fileOrDir(prev.Mode.IsDir()), l.from[rel], fileOrDir(d.IsDir()), layer))

			return
		}

		// A draft of a later layer wins whole.
		l.remove(rel)
	}

	if !draft {
		l.lower[key] = rel
	}

	l.from[rel] = layer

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

// remove takes the path rel and everything below it out of the merged view.
func (l *layering) remove(rel string) {
	for p := range l.merged {
		if p == rel || strings.HasPrefix(p, rel+"/") {
			delete(l.merged, p)
			delete(l.from, p)
		}
	}
}

// draftPath reports whether walk leaves the path rel out as a draft: a name
// on it starts with _ (or .), and is no file of a written stack or module.
func draftPath(rel string) bool {
	elements := strings.Split(rel, "/")
	for i, e := range elements {
		if ignored(e) && !writtenFile(strings.Join(elements[:i+1], "/")) {
			return true
		}
	}

	return false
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
// relative to rootDir, and one that leaves the repository (bound) is
// refused.
func layerDirs(rootDir string, layers []string, bound string) ([]string, error) {
	dirs := make([]string, 0, len(layers))

	var errs []error

	for _, layer := range layers {
		dir := path.Join(rootDir, layer)
		if dir == ".." || strings.HasPrefix(dir, "../") {
			errs = append(errs, fmt.Errorf("layers: %s is outside %s", layer, bound))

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

	dirs, err := layerDirs(cleanDir(subpath), m.Layers, boundRepository)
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
// in, the path of the workbook below it, written with /, and that boundary
// as the error of a layer that leaves it names it. It is the nearest
// directory at or above dir that holds .git, the root of its checkout, as a
// binding fetches the repository; else dir itself, whose workbook then has
// no layer outside it.
//
// The workbook directory is taken with its links followed (a junction or a
// symbolic link on the way to it, which an os.Root refuses to pass), and its
// checkout is looked for above where the links lead: a workbook that a link
// places into another checkout takes its layers from that one.
func LocalRoot(dir string) (root, rel, bound string, err error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", "", "", err
	}

	real, err := resolveLinks(abs)
	if err != nil {
		return "", "", "", err
	}

	for d := real; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return d, below(d, real), boundRepository, nil
		}

		if filepath.Dir(d) == d {
			break
		}
	}

	return real, rootLayer, boundWorkbook, nil
}

// LocalRootIn is LocalRoot for the workbook at dir of a node plan whose
// directory is base: its layers stay in base, the directory of the plan.
// A workbook outside base has no layer outside itself. Links are followed
// as LocalRoot follows them.
func LocalRootIn(base, dir string) (root, rel, bound string, err error) {
	absBase, err := filepath.Abs(base)
	if err != nil {
		return "", "", "", err
	}

	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", "", "", err
	}

	realBase, err := resolveLinks(absBase)
	if err != nil {
		return "", "", "", err
	}

	realDir, err := resolveLinks(absDir)
	if err != nil {
		return "", "", "", err
	}

	if r := below(realBase, realDir); r != "" {
		return realBase, r, boundPlan, nil
	}

	return realDir, rootLayer, boundOutsidePlan, nil
}

// StackRootIn is the directory the local stack at dir of a node plan whose
// directory is base is packed from, with the path of the stack below it,
// written with /: its local modules and parts may be anywhere in it
// (../modules). It is the root of the Git checkout that holds the plan,
// else the directory of the plan; a stack outside it is packed from its
// own directory only. Links are followed as LocalRoot follows them.
func StackRootIn(base, dir string) (root, rel string, err error) {
	bound, _, _, err := LocalRoot(base)
	if err != nil {
		return "", "", err
	}

	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", "", err
	}

	realDir, err := resolveLinks(absDir)
	if err != nil {
		return "", "", err
	}

	if r := below(bound, realDir); r != "" {
		return bound, r, nil
	}

	return realDir, rootLayer, nil
}

// resolveLinks is the absolute path p with every link on it followed:
// filepath.EvalSymlinks, which on Windows does not follow a junction (a
// mount point), so there each element that os.Readlink reads is followed.
// Readlink reads a symbolic link and a junction only: another reparse
// point, a OneDrive placeholder, is a plain directory here.
func resolveLinks(p string) (string, error) {
	if runtime.GOOS != "windows" {
		return filepath.EvalSymlinks(p)
	}

	const maxLinks = 255

	links := 0
	p = filepath.Clean(p)

	for {
		vol := filepath.VolumeName(p)
		rest := strings.Split(strings.Trim(p[len(vol):], `\`), `\`)
		cur := vol + `\`
		followed := false

		for i, e := range rest {
			if e == "" {
				continue
			}

			next := filepath.Join(cur, e)

			if _, err := os.Lstat(next); err != nil {
				return "", err
			}

			if target, err := os.Readlink(next); err == nil {
				if links++; links > maxLinks {
					return "", fmt.Errorf("%s: more than %d links", p, maxLinks)
				}

				p, followed = filepath.Join(append([]string{linkTarget(cur, target)}, rest[i+1:]...)...), true

				break
			}

			cur = next
		}

		if !followed {
			return cur, nil
		}
	}
}

// linkTarget is where the target of a link in the directory dir leads: an
// absolute target as it is, one rooted without a volume (\x on Windows) on
// the volume of dir, and a relative one below dir.
func linkTarget(dir, target string) string {
	switch {
	case filepath.IsAbs(target):
		return filepath.Clean(target)
	case filepath.VolumeName(target) == "" && len(target) > 0 && os.IsPathSeparator(target[0]):
		return filepath.Join(filepath.VolumeName(dir), target)
	default:
		return filepath.Join(dir, target)
	}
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
