// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// The kinds of the plain files of a tree, by the extension of their names
// (design §8): the extension decides the kind, the directory only sorts.
const (
	KindJob            = "job"
	KindNamespace      = "namespace"
	KindQuota          = "quota"
	KindNodePool       = "node-pool"
	KindACLPolicy      = "acl-policy"
	KindACLRole        = "acl-role"
	KindACLAuthMethod  = "acl-auth-method"
	KindACLBindingRule = "acl-binding-rule"
	// The network policies (of the cluster and of a namespace) and the
	// service intentions of a namespace.
	KindAdminNetworkPolicy = "admin-network-policy"
	KindNetworkPolicy      = "network-policy"
	KindServiceIntention   = "service-intention"
	KindVariable           = "variable"
	// KindVolume is a CSI volume of a namespace, registered (never
	// created) by its release.
	KindVolume = "volume"
	// The scheduler and the autopilot configuration of the region: one
	// each, owned by at most one release.
	KindSchedulerConfig = "scheduler-config"
	KindAutopilotConfig = "autopilot-config"
	KindObjectKind      = "object-kind"
	KindAdmissionPolicy = "admission-policy"
	KindExternalService = "external-service"
	KindCustomObject    = "custom-object"
	// KindSecret is a secret manifest of namespaces/<ns>/secrets/, which
	// becomes a secret block of the stack of its namespace.
	KindSecret = "secret"
)

// extensions maps the extension of a plain file to its kind, the longest
// first where one ends another.
var extensions = []struct{ ext, kind string }{
	{".norca.hcl", KindJob},
	{".namespace.hcl", KindNamespace},
	{".quota.hcl", KindQuota},
	{".pool.hcl", KindNodePool},
	{".acl.hcl", KindACLPolicy},
	{".role.hcl", KindACLRole},
	{".auth.hcl", KindACLAuthMethod},
	{".binding.hcl", KindACLBindingRule},
	{".admin-network.hcl", KindAdminNetworkPolicy},
	{".network.hcl", KindNetworkPolicy},
	{".intention.hcl", KindServiceIntention},
	{".var.hcl", KindVariable},
	{".volume.hcl", KindVolume},
	{".scheduler.hcl", KindSchedulerConfig},
	{".autopilot.hcl", KindAutopilotConfig},
	{".kind.hcl", KindObjectKind},
	{".admission.hcl", KindAdmissionPolicy},
	{".external.hcl", KindExternalService},
	{".object.hcl", KindCustomObject},
}

// extensionList lists the extensions of the kinds, for an error.
func extensionList() string {
	out := make([]string, 0, len(extensions))
	for _, e := range extensions {
		out = append(out, e.ext)
	}

	return strings.Join(out, ", ")
}

// sharedDir holds the objects of the region that are not inside a
// namespace, the stack SharedStack.
const sharedDir = "shared"

// oldSharedDirs are the earlier names of shared/: global/, which deployer
// v0.1.0 read, and cluster/. A workbook that still has one is refused.
var oldSharedDirs = []string{"global", "cluster"}

// oldDirError refuses a top-level directory of a workbook that is an earlier
// name of shared/: renaming the directory is all it takes.
type oldDirError struct {
	dir string
}

func (e *oldDirError) Error() string {
	return "the directory " + e.dir + "/ is now " + sharedDir + "/"
}

// sharedKinds are the kinds shared/ holds, namespaceKinds those of
// namespaces/<ns>/ (design §4).
var (
	sharedKinds = []string{
		KindNamespace, KindQuota, KindNodePool, KindACLPolicy, KindACLRole, KindACLAuthMethod, KindACLBindingRule,
		KindAdminNetworkPolicy, KindAdmissionPolicy, KindObjectKind, KindSchedulerConfig, KindAutopilotConfig,
	}
	namespaceKinds = []string{KindJob, KindVariable, KindVolume, KindExternalService, KindCustomObject, KindNetworkPolicy, KindServiceIntention}
)

// kindDirs is the directory of each kind, for the warning about a file in
// the directory of another kind.
var kindDirs = map[string]string{
	KindJob: "jobs", KindNamespace: "namespaces", KindQuota: "quotas", KindNodePool: "node-pools", KindACLPolicy: "acl",
	KindACLRole: "acl", KindACLAuthMethod: "acl", KindACLBindingRule: "acl",
	KindAdminNetworkPolicy: "network-policies", KindNetworkPolicy: "network-policies", KindServiceIntention: "intentions",
	KindVariable: "variables", KindVolume: "volumes", KindSchedulerConfig: "operator", KindAutopilotConfig: "operator", KindObjectKind: "object-kinds", KindAdmissionPolicy: "admission-policies",
	KindExternalService: "services", KindCustomObject: "objects",
}

// notSupported are the directories of kinds Rigger has no resource kind for
// yet (design §4.1, Kinds): a file in them is refused, never ignored. None
// since Consul KV entries have a kind.
var notSupported []string

// namespaceNotSupported are such directories inside namespaces/<ns>/;
// none since CSI volumes have a kind.
var namespaceNotSupported []string

// namespaceName is the rule of the name of a namespace directory: its
// stack workbook-ns-<ns> must be a stack name of Rigger (at most 63
// characters), so the name has at most 63-len("workbook-ns-") = 51; its
// release workbook-<ns> is then shorter than the 63 of a release name.
var namespaceName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,50}$`)

// The limits of the length of a path below the root (design §4, G10).
const (
	pathWarnLength = 200
	pathMaxLength  = 240
)

// File is a file of a tree.
type File struct {
	// Path is the path below the root of the tree, with slashes.
	Path string
	// Kind is the kind of the file (KindJob, ...).
	Kind string
	// Name is the name of the object: the file name before its extension,
	// or for a secret its path below secrets/.
	Name string
	Data []byte
}

// Namespace is the files of a directory namespaces/<ns>/.
type Namespace struct {
	Name    string
	Files   []File
	Secrets []File
}

// Tree is a tree as it was read: its manifest and its files.
type Tree struct {
	Manifest *Manifest
	// Shared are the files of shared/, the stack SharedStack.
	Shared     []File
	Namespaces []*Namespace
	// Stacks are the directories of stacks/, in name order; Modules the
	// files of each directory of modules/ by their paths below it.
	Stacks  []*WrittenStack
	Modules map[string]map[string][]byte
	// KV is the key space and the keys of kv/ (design §7.12); nil when the
	// tree has none.
	KV *KV
	// Warnings are what the reader found odd but read anyway.
	Warnings []string

	// kvFiles are the files of kv/ by their keys, until loadKV checks them.
	kvFiles map[string][]byte
	// ignored are the entries of _ignore.hcl.
	ignored []string
}

// Load reads the tree at the root of fsys (LoadAt): a layer of its manifest
// can't leave fsys.
func Load(fsys fs.FS) (*Tree, error) {
	return LoadAt(fsys, rootLayer)
}

// load reads a tree whose layers are merged already: its manifest, the raw
// list of its paths, which is checked before any file is read (design §4,
// file-system hazards), less those _ignore.hcl lists, and its plain files.
func load(fsys fs.FS) (*Tree, error) {
	ign, err := readIgnore(fsys)
	if err != nil {
		return nil, err
	}

	paths, warnings, err := walk(fsys, ign)
	if err != nil {
		return nil, err
	}

	m, err := LoadManifest(fsys)
	if err != nil {
		return nil, err
	}

	t := &Tree{Manifest: m, Warnings: append(warnings, ign.warnings()...), ignored: ign.list()}
	namespaces := map[string]*Namespace{}

	var (
		errs    []error
		oldDirs = map[string]bool{}
		old     *oldDirError
	)

	for _, p := range paths {
		err := t.add(fsys, p, namespaces)

		switch {
		case err == nil:
		case errors.As(err, &old):
			// Said once for each directory, not for each of its files.
			if !oldDirs[old.dir] {
				errs = append(errs, err)
			}

			oldDirs[old.dir] = true
		default:
			errs = append(errs, err)
		}
	}

	for _, name := range slices.Sorted(maps.Keys(namespaces)) {
		t.Namespaces = append(t.Namespaces, namespaces[name])
	}

	if err := t.loadKV(fsys); err != nil {
		errs = append(errs, err)
	}

	t.kvFiles = nil

	return t, errors.Join(errs...)
}

// add sorts one file into the tree.
func (t *Tree) add(fsys fs.FS, p string, namespaces map[string]*Namespace) error {
	parts := strings.Split(p, "/")

	if len(parts) == 1 {
		// The manifest and the files for people at the root.
		return nil
	}

	for _, dir := range notSupported {
		if p == dir || strings.HasPrefix(p, dir+"/") {
			return fmt.Errorf("%s: %s is not supported yet", p, dir+"/")
		}
	}

	if slices.Contains(oldSharedDirs, parts[0]) {
		return &oldDirError{dir: parts[0]}
	}

	switch parts[0] {
	case sharedDir:
		f, err := plainFile(fsys, p, sharedKinds)
		if err != nil {
			return err
		}

		t.warnDir(f, parts[1:])
		t.Shared = append(t.Shared, f)

		return nil
	case "namespaces":
		return t.addNamespaced(fsys, p, parts, namespaces)
	case kvDir:
		return t.addKV(fsys, p)
	case "stacks", "modules":
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}

		return t.addWritten(p, parts, data)
	}

	return fmt.Errorf("%s: %s/ is not a directory of a workbook (shared/, namespaces/, stacks/, modules/, kv/)", p, parts[0])
}

// addNamespaced sorts a file of namespaces/<ns>/ into its namespace.
func (t *Tree) addNamespaced(fsys fs.FS, p string, parts []string, namespaces map[string]*Namespace) error {
	if len(parts) < 3 {
		return fmt.Errorf("%s: a file of namespaces/ is in the directory of its namespace", p)
	}

	name := parts[1]
	if !namespaceName.MatchString(name) {
		return fmt.Errorf("%s: namespace %q: lower case letters, digits and -, at most 51, so that its stack workbook-ns-%s is a stack name", p, name, name)
	}

	if slices.Contains(namespaceNotSupported, parts[2]) {
		return fmt.Errorf("%s: namespaces/%s/%s/ is not supported yet", p, name, parts[2])
	}

	ns := namespaces[name]
	if ns == nil {
		ns = &Namespace{Name: name}
		namespaces[name] = ns
	}

	if parts[2] == "secrets" {
		secret, ok := strings.CutSuffix(strings.Join(parts[3:], "/"), ".hcl")
		if !ok || secret == "" {
			return fmt.Errorf("%s: a secret is a file <path>.hcl below secrets/", p)
		}

		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}

		ns.Secrets = append(ns.Secrets, File{Path: p, Kind: KindSecret, Name: secret, Data: data})

		return nil
	}

	f, err := plainFile(fsys, p, namespaceKinds)
	if err != nil {
		return err
	}

	if err := ownNamespace(f, name); err != nil {
		return err
	}

	t.warnDir(f, parts[2:])
	ns.Files = append(ns.Files, f)

	return nil
}

// ownNamespace refuses a file of namespaces/<ns>/ whose object names
// another namespace: the directory decides the namespace, and the servers
// keep the namespace a job names, so the object would land in another
// namespace, past the owners of the directory. A namespace attribute must
// be the directory's name, written as a plain string. A file that does not
// parse is left to the build, which names the syntax error.
func ownNamespace(f File, ns string) error {
	file, diags := hclsyntax.ParseConfig(f.Data, f.Path, hcl.InitialPos)
	if diags.HasErrors() {
		return nil
	}

	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return nil
	}

	for _, b := range body.Blocks {
		a := b.Body.Attributes["namespace"]
		if a == nil {
			continue
		}

		if got := literal(a); got != ns {
			what := fmt.Sprintf("namespace %q", got)
			if got == "" {
				what = "a namespace that is not a plain string"
			}

			return fmt.Errorf("%s:%d: %s in a file of namespaces/%s/: the directory is the namespace of its objects; leave the attribute out, or move the file to the directory of its namespace",
				f.Path, a.SrcRange.Start.Line, what, ns)
		}
	}

	return nil
}

// plainFile reads a plain file whose kind must be one of allowed.
func plainFile(fsys fs.FS, p string, allowed []string) (File, error) {
	base := path.Base(p)
	kind, name := kindOf(base)

	switch {
	case kind == "":
		return File{}, fmt.Errorf("%s: the extension names no kind (%s)", p, extensionList())
	case !slices.Contains(allowed, kind):
		return File{}, fmt.Errorf("%s: a %s does not belong in %s/", p, kind, strings.SplitN(p, "/", 2)[0])
	case name == "":
		return File{}, fmt.Errorf("%s: the file name before the extension is the name of the object", p)
	case !objectName.MatchString(name):
		return File{}, fmt.Errorf("%s: the name of the object %q: lower case letters, digits, - and _, starting with a letter or digit, at most 63 characters (the rule of Rigger)", p, name)
	}

	data, err := fs.ReadFile(fsys, p)
	if err != nil {
		return File{}, err
	}

	f := File{Path: p, Kind: kind, Name: name, Data: data}
	if err := ownLabel(f); err != nil {
		return File{}, err
	}

	return f, nil
}

// objectName is the rule of the name of an object, the part of its file
// name before the extension (Rigger's resource names).
var objectName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// ownLabel refuses a file whose block is labelled with another name than
// the file's: Rigger names a resource by its file and refuses the plan of
// such a one. The kinds that exist once in a region have no label. A file
// that does not parse is left to the build, which names the syntax error.
func ownLabel(f File) error {
	if f.Kind == KindSchedulerConfig || f.Kind == KindAutopilotConfig {
		return nil
	}

	if label, _ := blockOf(f, ""); label != "" && label != f.Name {
		return fmt.Errorf("%s: the block is labelled %q; the name of the object is that of its file, %q", f.Path, label, f.Name)
	}

	return nil
}

// kindOf returns the kind of a file name and the name before its extension;
// "" for a name whose extension names no kind.
func kindOf(base string) (kind, name string) {
	for _, e := range extensions {
		if n, ok := strings.CutSuffix(base, e.ext); ok {
			return e.kind, n
		}
	}

	return "", ""
}

// warnDir warns about a file whose directory names another kind: the
// extension decides, the directory only sorts (design §4, naming rules).
func (t *Tree) warnDir(f File, dirs []string) {
	if len(dirs) < 2 {
		return
	}

	dir := dirs[0]
	if want := kindDirs[f.Kind]; want != "" && dir != want && slices.Contains(slices.Collect(maps.Values(kindDirs)), dir) {
		t.Warnings = append(t.Warnings, fmt.Sprintf("%s: a %s in %s/ (the extension decides the kind)", f.Path, f.Kind, dir))
	}
}

// walk lists the files of a tree and checks the raw paths before any file
// is read: no symbolic link, no name that breaks a checkout on another file
// system (case, characters, names and length that Windows refuses).
func walk(fsys fs.FS, ign *ignoreSet) ([]string, []string, error) {
	var (
		paths    []string
		warnings []string
		errs     []error
	)

	lower := map[string]string{}

	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if p == "." {
			return nil
		}

		// What _ignore.hcl leaves out is not checked either.
		if ign.drops(p, d.IsDir()) {
			if d.IsDir() {
				return fs.SkipDir
			}

			return nil
		}

		base := d.Name()
		if ignored(base) && !writtenFile(p) {
			// kv/_kv.hcl and _ignore.hcl are read all the same: a link is
			// refused there too.
			if (p == kvControl || p == ignoreFile) && d.Type()&fs.ModeSymlink != 0 {
				errs = append(errs, fmt.Errorf("%s: a symbolic link (the workbook has none)", p))
			}

			if base == ignoreFile && p != ignoreFile {
				errs = append(errs, fmt.Errorf("%s: %s is read only in the root directory", p, ignoreFile))
			}

			if d.IsDir() {
				return fs.SkipDir
			}

			return nil
		}

		if d.Type()&fs.ModeSymlink != 0 {
			errs = append(errs, fmt.Errorf("%s: a symbolic link (the workbook has none)", p))

			return nil
		}

		if msg := badName(base); msg != "" {
			errs = append(errs, fmt.Errorf("%s: %s", p, msg))
		}

		switch n := len(p); {
		case n > pathMaxLength:
			errs = append(errs, fmt.Errorf("%s: the path is %d characters long, at most %d", p, n, pathMaxLength))
		case n > pathWarnLength:
			warnings = append(warnings, fmt.Sprintf("%s: the path is %d characters long (more than %d breaks some checkouts)", p, n, pathWarnLength))
		}

		key := strings.ToLower(p)
		if other, ok := lower[key]; ok {
			errs = append(errs, fmt.Errorf("%s and %s differ only by case", other, p))
		}

		lower[key] = p

		if !d.IsDir() {
			paths = append(paths, p)
		}

		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	return paths, warnings, errors.Join(errs...)
}

// ignored reports whether a name is left out of the tree: drafts and
// snippets start with _ or . (design §4, naming rules).
func ignored(base string) bool {
	return strings.HasPrefix(base, "_") || strings.HasPrefix(base, ".")
}

// writtenFile reports whether p, a file or directory whose name starts
// with _, is inside the directory of a written stack or module: one of its
// files (a template helper, a script), as rigger reads them, not a draft. The stack and
// module directories themselves are drafts with a leading _ as elsewhere.
func writtenFile(p string) bool {
	parts := strings.Split(p, "/")

	return len(parts) >= 3 && (parts[0] == "stacks" || parts[0] == "modules") &&
		strings.HasPrefix(parts[len(parts)-1], "_")
}

// windowsReserved are the device names Windows refuses as file names, with
// any extension.
var windowsReserved = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// badName says why a file or directory name breaks a checkout on Windows;
// "" when it does not.
func badName(base string) string {
	if i := strings.IndexAny(base, `<>:"|?*\`); i >= 0 {
		return fmt.Sprintf("the character %q is not allowed in a name", base[i])
	}

	for _, r := range base {
		if r < 0x20 {
			return "a control character is not allowed in a name"
		}
	}

	if strings.HasSuffix(base, ".") || strings.HasSuffix(base, " ") {
		return "a name does not end with a dot or a space"
	}

	stem, _, _ := strings.Cut(base, ".")
	if windowsReserved[strings.ToUpper(stem)] {
		return fmt.Sprintf("%s is a reserved name on Windows", stem)
	}

	return ""
}
