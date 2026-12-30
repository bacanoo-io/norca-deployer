// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// MinNodeDriftInterval is the least node_drift_interval: a check runs many
// commands on every node, and the certificates and files that it looks at do
// not change by the minute.
const MinNodeDriftInterval = 10 * time.Minute

// FilePrefix makes a GitOps setting the content of a local file.
const FilePrefix = "!file:"

var gitOpsNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// expandLabelledBindings turns `binding "name" { ... }` blocks, which HCL
// decodes as objects keyed by their label, into bindings with a name.
func expandLabelledBindings(list []any, at string) ([]any, error) {
	return expandLabelled(list, at, reflectBinding)
}

// expandLabelled turns labelled blocks of the struct type t into list items
// with the label as their name (expandLabelledBindings, LabelledBlock).
func expandLabelled(list []any, at string, t reflect.Type) ([]any, error) {
	var res []any
	for i, item := range list {
		obj, err := single(item, fmt.Sprintf("%s[%d]", at, i))
		if err != nil {
			return nil, err
		}
		if !isLabelled(obj, t) {
			res = append(res, item)
			continue
		}
		labels := slices.Sorted(maps.Keys(obj))
		for _, label := range labels {
			blocks, ok := obj[label].([]map[string]any)
			if !ok {
				return nil, &unknownKeyError{path: fmt.Sprintf("%s[%d]", at, i), key: label, in: t}
			}
			for _, block := range blocks {
				named := map[string]any{"name": hclLabel(label)}
				maps.Copy(named, block)
				res = append(res, named)
			}
		}
	}
	return res, nil
}

// isLabelled reports whether the object HCL made of a block of the struct
// type t holds labelled blocks (each label with the bodies of its blocks)
// rather than being the body of an unlabelled block. The two have the same
// form, so the shape decides, not the names alone, since a label may be the
// name of a key of t (binding "github" { github { ... } }): a label holds a
// list of objects, never a value; a key that is no key of t can only be a
// label; and when every key is also a key of t, the objects are the bodies
// of labelled blocks if their keys are keys of t, while the objects of an
// unlabelled block's own blocks (the url of its forgejo block) are not.
func isLabelled(obj map[string]any, t reflect.Type) bool {
	if len(obj) == 0 {
		return false
	}

	everyKeyIsAField := true
	for key, v := range obj {
		if _, isBlocks := v.([]map[string]any); !isBlocks {
			return false
		}
		if _, isField := fieldByTag(t, key); !isField {
			everyKeyIsAField = false
		}
	}
	if !everyKeyIsAField {
		return true
	}

	for _, v := range obj {
		bodies, _ := v.([]map[string]any) // every value is a list of objects: checked above
		for _, body := range bodies {
			for key := range body {
				if _, isField := fieldByTag(t, key); !isField {
					return false
				}
			}
		}
	}
	return true
}

// UnmarshalYAML reads a binding and refuses a key it does not have: a key
// that is ignored would have a stack applied in another way than the plan
// says. The keys below the binding are checked by checkKnownKeys.
func (b *GitOpsBinding) UnmarshalYAML(node *yaml.Node) error {
	if err := knownKeys(node, reflectBinding, "gitops binding"); err != nil {
		return err
	}
	type plain GitOpsBinding
	return node.Decode((*plain)(b))
}

// UnmarshalYAML reads the tree line of a plan and refuses a key it does
// not have.
func (t *TreeStage) UnmarshalYAML(node *yaml.Node) error {
	if err := knownKeys(node, reflect.TypeFor[TreeStage](), "workbook"); err != nil {
		return err
	}
	type plain TreeStage
	if err := node.Decode((*plain)(t)); err != nil {
		return err
	}
	switch {
	case t.Path == "":
		return errors.New("workbook: path is the root of the workbook")
	case t.Mode != "" && t.Mode != GitOpsModeApply && t.Mode != GitOpsModePlanOnly:
		return fmt.Errorf("workbook: mode %q is not %s or %s", t.Mode, GitOpsModeApply, GitOpsModePlanOnly)
	}
	return nil
}

// UnmarshalYAML reads the tree block of a binding, which has no keys. Its
// presence makes the binding a workbook binding, so it must be a block (a
// mapping): `workbook: false` is no "not a workbook".
func (t *GitOpsTree) UnmarshalYAML(node *yaml.Node) error {
	n := node
	if n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("gitops binding workbook (line %d): workbook is a block (workbook: {} in YAML) and has no value; leave it out for a stack binding", node.Line)
	}
	if err := knownKeys(node, reflect.TypeFor[GitOpsTree](), "gitops binding workbook"); err != nil {
		return err
	}
	return nil
}

// UnmarshalYAML reads a policy and refuses a key it does not have.
func (p *GitOpsPolicy) UnmarshalYAML(node *yaml.Node) error {
	if err := knownKeys(node, reflect.TypeFor[GitOpsPolicy](), "gitops binding policy"); err != nil {
		return err
	}
	type plain GitOpsPolicy
	return node.Decode((*plain)(p))
}

// knownKeys refuses a key of a YAML mapping that is no field of t, its own
// or one a merge key (<<) brings. Anything but a mapping is left to the
// decoder, which says what is wrong.
func knownKeys(node *yaml.Node, t reflect.Type, what string) error {
	for _, kv := range mappingPairs(node) {
		if _, ok := fieldByTag(t, kv.key.Value); !ok {
			return unknownKey(what, kv, t)
		}
	}
	return nil
}

func (p *DeploymentPlan) validateGitOps() error {
	var configs []*GitOpsConfig
	if p.Rigger != nil {
		configs = append(configs, p.Rigger.GitOps)
	}
	configs = append(configs, p.GitOps)
	seen := map[string]bool{}
	for _, g := range configs {
		if g == nil {
			continue
		}
		if g.LogBufferSize < 0 {
			return fmt.Errorf("gitops: log_buffer_size can't be negative")
		}
		if g.DebounceDuration != "" {
			if d, err := time.ParseDuration(g.DebounceDuration); err != nil || d < 0 {
				return fmt.Errorf("gitops: invalid debounce_duration %q", g.DebounceDuration)
			}
		}
		if err := g.validateNodeDrift(); err != nil {
			return err
		}
		for _, b := range g.AllBindings() {
			if err := validateBinding(&b, seen); err != nil {
				return err
			}
		}
	}
	if p.Tree != nil && seen[WorkbookBinding] {
		return fmt.Errorf("gitops: the name %q belongs to the workbook of the plan: give the binding another one", WorkbookBinding)
	}
	// The daemon runs the bindings of both blocks with one set of
	// notifications: a notification may name a binding of either.
	for _, g := range configs {
		if g == nil {
			continue
		}
		if err := validateNotifications(g, seen); err != nil {
			return err
		}
	}
	return p.validateDaemonSettings()
}

// validateNodeDrift refuses a node_drift_interval that is no duration or too
// short, and one of a block that is not enabled: no daemon would run it.
func (g *GitOpsConfig) validateNodeDrift() error {
	if g.NodeDriftInterval == "" {
		return nil
	}
	if d, err := time.ParseDuration(g.NodeDriftInterval); err != nil || d < MinNodeDriftInterval {
		return fmt.Errorf(`gitops: node_drift_interval %q: a duration of at least 10m, such as "6h", or leave the key out to turn the check off`, g.NodeDriftInterval)
	}
	if !g.Enabled {
		return errors.New("gitops: node_drift_interval needs enabled = true in the same block: the GitOps daemon compares the nodes")
	}
	return nil
}

// validateDaemonSettings refuses two enabled GitOps blocks that set a
// setting of the daemon to different values, or a notification of one
// name: the daemon has one of each.
func (p *DeploymentPlan) validateDaemonSettings() error {
	var debounce, nodeDrift time.Duration
	var buffer int
	notes := map[string]bool{}
	for i, g := range p.enabledGitOpsConfigs() {
		if g.DebounceDuration != "" {
			d, _ := time.ParseDuration(g.DebounceDuration)
			if i > 0 && debounce != 0 && d != debounce {
				return fmt.Errorf("gitops: debounce_duration is %s in rigger.gitops and %s in gitops: the daemon has one", debounce, d)
			}
			debounce = d
		}
		if g.LogBufferSize != 0 {
			if i > 0 && buffer != 0 && g.LogBufferSize != buffer {
				return fmt.Errorf("gitops: log_buffer_size is %d in rigger.gitops and %d in gitops: the daemon has one", buffer, g.LogBufferSize)
			}
			buffer = g.LogBufferSize
		}
		if g.NodeDriftInterval != "" {
			d, _ := time.ParseDuration(g.NodeDriftInterval)
			if i > 0 && nodeDrift != 0 && d != nodeDrift {
				return fmt.Errorf("gitops: node_drift_interval is %s in rigger.gitops and %s in gitops: the daemon has one", nodeDrift, d)
			}
			nodeDrift = d
		}
		for _, n := range g.AllNotifications() {
			if notes[n.Name] {
				return fmt.Errorf("gitops notification %s: the name is given in rigger.gitops and in gitops", n.Name)
			}
			notes[n.Name] = true
		}
	}
	return nil
}

// WithMode is a copy of the binding whose policy has mode (apply or
// plan-only); the binding is not changed.
func (b *GitOpsBinding) WithMode(mode string) *GitOpsBinding {
	c := *b
	p := GitOpsPolicy{}
	if b.Policy != nil {
		p = *b.Policy
	}
	p.Mode = mode
	c.Policy = &p
	return &c
}

// WithFull returns a copy of the binding whose runs send every stack
// (--full).
func (b *GitOpsBinding) WithFull() *GitOpsBinding {
	c := *b
	p := GitOpsPolicy{}
	if b.Policy != nil {
		p = *b.Policy
	}
	p.Full = true
	c.Policy = &p
	return &c
}

// checkNotGenerated refuses a generated value or NKey (!generate:,
// !nkey-seed:, !nkey-public:) in a secret of a binding: apply makes them for
// the values of a binding only, and resolves the secrets as secrets, so such
// a form would be sent as its own text (an HMAC key anybody can read), and
// gitops run and the daemon, which never make one, would fail on it every
// run.
func checkNotGenerated(b *GitOpsBinding) error {
	type setting struct{ name, value string }
	var settings []setting
	if _, repo := b.RepoBlock(); repo != nil {
		settings = append(settings, setting{"auth_secret", repo.AuthSecret}, setting{"ssh_private_key", repo.SSHPrivateKey},
			setting{"known_hosts", repo.KnownHosts}, setting{"ca_cert_pem", repo.CACertPEM})
	}
	if b.Webhook != nil {
		settings = append(settings, setting{"webhook.secret_key", b.Webhook.SecretKey})
	}
	if b.Verify != nil {
		for _, k := range b.Verify.PublicKeys {
			settings = append(settings, setting{"verify.public_keys", k})
		}
	}
	for _, s := range settings {
		if f := GeneratedForm(s.value); f != "" {
			return fmt.Errorf("gitops binding %s: %s: %q: a generated value or NKey is made by apply for the values of a binding only: "+
				"give this secret with !enc: or !file:", b.Name, s.name, f)
		}
	}
	return nil
}

// ValidateGitOpsBinding checks a binding that is not part of a plan (the
// watch block of norca-workbook.hcl) as the plan's bindings are checked.
func ValidateGitOpsBinding(b *GitOpsBinding) error {
	return validateBinding(b, map[string]bool{})
}

func validateBinding(b *GitOpsBinding, seen map[string]bool) error {
	if !gitOpsNameRe.MatchString(b.Name) {
		return fmt.Errorf("gitops: binding name %q is invalid", b.Name)
	}
	if seen[b.Name] {
		return fmt.Errorf("gitops: duplicate binding %q", b.Name)
	}
	seen[b.Name] = true
	if err := checkNotGenerated(b); err != nil {
		return err
	}

	blocks := 0
	for _, set := range []bool{b.Forgejo != nil, b.Gitea != nil, b.GitHub != nil, b.GitLab != nil} {
		if set {
			blocks++
		}
	}
	if b.IsSource() {
		if err := validateSourceBinding(b, blocks); err != nil {
			return err
		}
		return validatePolicy(b)
	}
	if b.Version != "" || b.Registry != "" {
		return fmt.Errorf("gitops binding %s: version and registry are keys of a binding of a published stack, which has a source", b.Name)
	}
	if blocks != 1 {
		return fmt.Errorf("gitops binding %s: needs exactly one of forgejo, gitea, github and gitlab", b.Name)
	}
	switch b.Provider {
	case "", "forgejo", "gitea", "github", "gitlab":
	default:
		return fmt.Errorf("gitops binding %s: unknown provider %q", b.Name, b.Provider)
	}
	block, repo := b.RepoBlock()
	if repo.URL == "" {
		return fmt.Errorf("gitops binding %s: the url of the %s block is required", b.Name, block)
	}
	// The region of a run is not known before it: the binding's region, else
	// a stand-in, checks the subpath here, as the values files below.
	if _, err := BindingPath(repo.Subpath, cmp.Or(b.Region, standInRegion)); err != nil {
		return fmt.Errorf("gitops binding %s: %w", b.Name, err)
	}
	// A binding pinned with ref follows no branch: the fetch takes ref,
	// and a push to a branch must not deploy that branch in its place.
	if repo.Ref != "" && repo.Branch != "" {
		return fmt.Errorf("gitops binding %s: branch and ref exclude each other: ref pins the binding to one revision, branch follows a branch", b.Name)
	}
	if repo.Ref != "" && b.Webhook != nil && len(b.Webhook.FilterBranches) > 0 {
		return fmt.Errorf("gitops binding %s: a binding pinned with ref takes no webhook.filter_branches: "+
			"a push to such a branch would deploy the branch in place of ref %q", b.Name, repo.Ref)
	}

	if b.Verify.Active() && len(b.Verify.PublicKeys) == 0 {
		return fmt.Errorf("gitops binding %s: verify needs public_keys", b.Name)
	}

	// A binding without verify is taken: whether the servers evaluate
	// stacks in a process of their own is asked when it runs
	// (GitOpsVerifyWarning).
	if err := validateMode(b); err != nil {
		return err
	}

	return validatePolicy(b)
}

// validateMode refuses a policy mode other than apply and plan-only.
func validateMode(b *GitOpsBinding) error {
	switch b.Mode() {
	case GitOpsModePlanOnly, GitOpsModeApply:
		return nil
	}
	return fmt.Errorf("gitops binding %s: policy mode %q is not %s or %s", b.Name, b.Mode(), GitOpsModeApply, GitOpsModePlanOnly)
}

// GitOpsVerifyWarning warns of the rule a binding without a verify block is
// held to when it runs (GitOpsVerifyRule): one that applies, or that a
// webhook or the poll runs to plan, sends its stack unsigned to the
// servers. "" for a binding the rule does not touch: a signed one, one of a
// published stack (its registry signs it), and one that plans run by hand.
func GitOpsVerifyWarning(b *GitOpsBinding) string {
	switch {
	case b.IsSource() || b.Verify.Active():
		return ""
	case !b.PlanOnly():
		return fmt.Sprintf("gitops binding %s: mode apply %s", b.Name, GitOpsVerifyRule)
	case b.Webhook != nil || b.PollInterval() > 0:
		return fmt.Sprintf("gitops binding %s: a plan-only binding that a webhook or the poll runs %s", b.Name, GitOpsVerifyRule)
	}
	return ""
}

// gitOpsWarnings warn of the bindings the servers are asked about when
// they run (GitOpsVerifyWarning), and of a binding of another region than
// the plan's, which its run refuses: the servers of the plan are of its
// region only. They also warn of a notification that waits for the event of
// a check that is off.
func (p *DeploymentPlan) gitOpsWarnings() []string {
	var res []string
	for _, b := range p.AllGitOpsBindings() {
		if w := GitOpsVerifyWarning(&b); w != "" {
			res = append(res, w)
		}
		if b.Region != "" && b.Region != p.Metadata.Region {
			res = append(res, fmt.Sprintf("gitops binding %s: region %s is not the region of the plan (%s): every region is its own cluster, and the run refuses it", b.Name, b.Region, p.Metadata.Region))
		}
	}
	if p.NodeDriftInterval() == 0 {
		for _, g := range p.enabledGitOpsConfigs() {
			for _, n := range g.AllNotifications() {
				if slices.Contains(n.Events, NotifyNodeDrifted) {
					res = append(res, fmt.Sprintf("gitops notification %s: the event %s is never sent: node_drift_interval is not set", n.Name, NotifyNodeDrifted))
				}
			}
		}
	}
	return res
}

// sourceNameRe is the name of a published stack: <namespace>/<name> or
// <name>, as the registries name them.
var sourceNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*(/[a-z0-9][a-z0-9._-]*)?$`)

// validateSourceBinding checks a binding of a published stack: the servers
// fetch it and check its signatures, so it has no repository, no webhook,
// no verify block, no values files and no tree.
func validateSourceBinding(b *GitOpsBinding, blocks int) error {
	switch {
	case !sourceNameRe.MatchString(b.Source):
		return fmt.Errorf("gitops binding %s: source %q is not <namespace>/<name> or <name> of a registry", b.Name, b.Source)
	case blocks > 0 || b.Provider != "":
		return fmt.Errorf("gitops binding %s: a binding of a published stack (source) has no repository: the servers fetch the stack from the registry", b.Name)
	case b.Webhook != nil:
		return fmt.Errorf("gitops binding %s: a binding of a published stack has no webhook: its poll looks for new versions", b.Name)
	case b.Verify.Active():
		return fmt.Errorf("gitops binding %s: a binding of a published stack has no verify block: the servers check the signatures of the stack (trusted keys of the registry)", b.Name)
	case len(b.ValuesFiles) > 0:
		return fmt.Errorf("gitops binding %s: a binding of a published stack takes values, not values_files", b.Name)
	case b.IsTree():
		return fmt.Errorf("gitops binding %s: a workbook binding has a repository, not a source", b.Name)
	case strings.ContainsAny(b.Version, "\n\r"):
		return fmt.Errorf("gitops binding %s: version %q is not a constraint", b.Name, b.Version)
	}
	return validateMode(b)
}

// RegionPlaceholder in an entry of values_files, and in the subpath of a
// binding (BindingPath), stands for the region of the run: the binding's
// region, else the region of the servers.
const RegionPlaceholder = "${region}"

// standInRegion stands for the region of a binding that names none when it
// is validated: a region name, as the servers' is.
const standInRegion = "global"

// ValuesFile is the file an entry of values_files names in region, and
// whether it is optional: RegionPlaceholder is replaced by region, and a
// trailing ? (only the last character) makes the file optional and is
// removed. The file must be a *.vars.hcl below the subpath: no element of
// the entry is empty (an absolute path has one) or .., the last is no . (a
// directory may be, as in ./values/prod.vars.hcl), as the pattern of the
// Binding kind says too, and the file it names in region stays below the
// subpath. A $ that does not start RegionPlaceholder is refused: there is no
// other placeholder.
func ValuesFile(entry, region string) (name string, optional bool, err error) {
	name, optional = strings.CutSuffix(entry, "?")
	if strings.Contains(strings.ReplaceAll(name, RegionPlaceholder, ""), "$") {
		return "", false, fmt.Errorf("values file %q: %s is the only placeholder", entry, RegionPlaceholder)
	}

	below := fmt.Errorf("values file %q: a *.vars.hcl file below the subpath, with no empty or .. element", entry)
	elements := strings.Split(name, "/")
	if slices.ContainsFunc(elements, func(e string) bool { return e == "" || e == ".." }) || elements[len(elements)-1] == "." {
		return "", false, below
	}

	name = path.Clean(strings.ReplaceAll(name, RegionPlaceholder, region))
	if path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") || !strings.HasSuffix(name, ".vars.hcl") {
		return "", false, below
	}

	return name, optional, nil
}

// BindingPath is the directory the subpath of a stack or workbook binding
// names in region: RegionPlaceholder is replaced by region, as in an entry of
// values_files (ValuesFile), so that one binding of each region can point to
// stacks/regions/${region}. A $ that does not start RegionPlaceholder is
// refused, and so is an element .. before or after the region is put in. A
// subpath that names the region needs a region name (CheckRegionName).
func BindingPath(subpath, region string) (string, error) {
	if strings.Contains(strings.ReplaceAll(subpath, RegionPlaceholder, ""), "$") {
		return "", fmt.Errorf("subpath %q: %s is the only placeholder", subpath, RegionPlaceholder)
	}

	if strings.Contains(subpath, RegionPlaceholder) {
		if err := CheckRegionName(region); err != nil {
			return "", fmt.Errorf("subpath %q names %s: %w", subpath, RegionPlaceholder, err)
		}

		subpath = strings.ReplaceAll(subpath, RegionPlaceholder, region)
	}

	if slices.Contains(strings.Split(subpath, "/"), "..") {
		return "", fmt.Errorf("subpath %q leaves the repository", subpath)
	}

	return subpath, nil
}

// CheckRegionName refuses a region that is no region name: one that is
// empty, has a separator, a .. or a space, or another character than
// letters, digits, '_', '.' and '-' (not first). The region a run reads
// from the servers or takes from the binding names its values files.
func CheckRegionName(region string) error {
	if !locationNameRe.MatchString(region) || strings.Contains(region, "..") {
		return fmt.Errorf("the region %q is no region name: letters, digits, '_', '.' or '-' (not first), and no ..", region)
	}

	return nil
}

// ValuesFilesNameRegion reports whether an entry of the binding's
// values_files names the region (RegionPlaceholder).
func (b *GitOpsBinding) ValuesFilesNameRegion() bool {
	return slices.ContainsFunc(b.ValuesFiles, func(f string) bool {
		return strings.Contains(f, RegionPlaceholder)
	})
}

// validatePolicy checks the policy of a binding.
func validatePolicy(b *GitOpsBinding) error {
	if p := b.Policy; p != nil {
		switch {
		case !b.IsTree() && p.AutoApply != nil:
			return fmt.Errorf("gitops binding %s: policy auto_apply is a key of a workbook binding", b.Name)
		case !b.IsTree() && p.Heal != nil:
			return fmt.Errorf("gitops binding %s: policy heal is a key of a workbook binding: a stack binding has drift = \"heal\"", b.Name)
		case b.IsTree() && p.Drift != "":
			return fmt.Errorf("gitops binding %s: policy drift is a key of a stack binding: a workbook binding names the kinds it heals in heal", b.Name)
		case p.Drift != "" && p.Drift != GitOpsDriftReport && p.Drift != GitOpsDriftHeal:
			return fmt.Errorf("gitops binding %s: policy drift %q is not %s or %s", b.Name, p.Drift, GitOpsDriftReport, GitOpsDriftHeal)
		case b.IsTree() && (p.Test != "" || p.OnTestFailure != ""):
			return fmt.Errorf("gitops binding %s: policy test and on_test_failure are keys of a stack binding: a workbook binding has limits.test and limits.on_failure in its workbook configuration", b.Name)
		case p.Test != "" && p.Test != GitOpsTestOff && p.Test != GitOpsTestAfterApply:
			return fmt.Errorf("gitops binding %s: policy test %q is not %s or %s", b.Name, p.Test, GitOpsTestOff, GitOpsTestAfterApply)
		case p.OnTestFailure != "" && p.OnTestFailure != GitOpsOnTestReport && p.OnTestFailure != GitOpsOnTestRollback:
			return fmt.Errorf("gitops binding %s: policy on_test_failure %q is not %s or %s", b.Name, p.OnTestFailure, GitOpsOnTestReport, GitOpsOnTestRollback)
		case p.OnTestFailure != "" && p.Test != GitOpsTestAfterApply:
			return fmt.Errorf("gitops binding %s: policy on_test_failure needs test = %q", b.Name, GitOpsTestAfterApply)
		}
		if p.DriftInterval != "" && p.DriftInterval != GitOpsPollOff {
			d, err := time.ParseDuration(p.DriftInterval)
			if err != nil || d < MinGitOpsDriftInterval {
				return fmt.Errorf("gitops binding %s: policy drift_interval %q: a duration of at least %s, or %q", b.Name, p.DriftInterval, MinGitOpsDriftInterval, GitOpsPollOff)
			}
		}
	}

	if b.IsTree() && len(b.ValuesFiles) > 0 {
		return fmt.Errorf("gitops binding %s: a workbook binding takes no values_files: its written stacks have their values/", b.Name)
	}
	// The region of a run is not known before it: the binding's region, else
	// a stand-in, checks the paths here. A run checks them again in its own.
	region := b.Region
	if region == "" {
		region = standInRegion
	}
	for _, f := range b.ValuesFiles {
		if _, _, err := ValuesFile(f, region); err != nil {
			return fmt.Errorf("gitops binding %s: %w", b.Name, err)
		}
	}

	if b.IsTree() && b.Namespace != "" {
		return fmt.Errorf("gitops binding %s: a workbook binding has no namespace: each stack of the workbook has its own", b.Name)
	}

	if p := b.Policy; p != nil {
		if p.PollInterval != "" && p.PollInterval != GitOpsPollOff {
			d, err := time.ParseDuration(p.PollInterval)
			if err != nil || d < MinGitOpsPollInterval {
				return fmt.Errorf("gitops binding %s: policy poll_interval %q: a duration of at least %s, or %q", b.Name, p.PollInterval, MinGitOpsPollInterval, GitOpsPollOff)
			}
		}
		if p.MaxFailures != nil && *p.MaxFailures < 0 {
			return fmt.Errorf("gitops binding %s: policy max_failures can't be negative", b.Name)
		}
		if _, err := ParseChangeWindow(p.Window); err != nil {
			return fmt.Errorf("gitops binding %s: policy window %w", b.Name, err)
		}
	}

	if w := b.Webhook; w != nil {
		if w.SecretKey == "" {
			return fmt.Errorf("gitops binding %s: the webhook needs a secret_key", b.Name)
		}
		// The daemon runs push and release events only, and a tag only
		// through filter_tags: other settings would never fire.
		for _, e := range w.Events {
			switch strings.ToLower(e) {
			case "push":
			case "release":
				if len(w.FilterTags) == 0 {
					return fmt.Errorf("gitops binding %s: the release event needs filter_tags: a release runs the binding for the tags they match", b.Name)
				}
			default:
				return fmt.Errorf("gitops binding %s: webhook event %q is not push or release", b.Name, e)
			}
		}
		for _, list := range [][]string{w.FilterBranches, w.FilterTags} {
			for _, pattern := range list {
				if _, err := path.Match(pattern, ""); err != nil {
					return fmt.Errorf("gitops binding %s: invalid filter %q", b.Name, pattern)
				}
			}
		}
	}
	return nil
}

// GitOpsDebounce returns the debounce window: the one of the first enabled
// GitOps block that sets it (validation refuses two different ones); 0
// means the default.
func (p *DeploymentPlan) GitOpsDebounce() time.Duration {
	for _, g := range p.enabledGitOpsConfigs() {
		if g.DebounceDuration != "" {
			d, _ := time.ParseDuration(g.DebounceDuration)
			return d
		}
	}
	return 0
}

// GitOpsLogBufferSize returns the size of the log buffer, as
// GitOpsDebounce; 0 means the default.
func (p *DeploymentPlan) GitOpsLogBufferSize() int {
	for _, g := range p.enabledGitOpsConfigs() {
		if g.LogBufferSize != 0 {
			return g.LogBufferSize
		}
	}
	return 0
}

// NodeDriftInterval returns how long the daemon waits between two checks of
// the nodes, as GitOpsDebounce; 0 means that it does not check them.
func (p *DeploymentPlan) NodeDriftInterval() time.Duration {
	for _, g := range p.enabledGitOpsConfigs() {
		if g.NodeDriftInterval != "" {
			d, _ := time.ParseDuration(g.NodeDriftInterval)
			return d
		}
	}
	return 0
}

// enabledGitOpsConfigs are the GitOps blocks whose settings the daemon
// takes: the enabled ones, rigger.gitops before the top-level gitops. A
// disabled block runs nothing, so its settings count for nothing either.
func (p *DeploymentPlan) enabledGitOpsConfigs() []*GitOpsConfig {
	var res []*GitOpsConfig
	if p.Rigger != nil && p.Rigger.GitOps != nil && p.Rigger.GitOps.Enabled {
		res = append(res, p.Rigger.GitOps)
	}
	if p.GitOps != nil && p.GitOps.Enabled {
		res = append(res, p.GitOps)
	}
	return res
}

// ResolvedGitOpsBindings returns copies of the bindings with their secrets
// decrypted by resolve and their !file: settings read. Only the copies hold
// them, and resolve must refuse what it can't decrypt.
func (p *DeploymentPlan) ResolvedGitOpsBindings(resolve func(string) (string, error)) ([]GitOpsBinding, error) {
	bindings := p.AllGitOpsBindings()
	value := func(name, v string) (string, error) {
		if file, ok := strings.CutPrefix(v, FilePrefix); ok {
			data, err := os.ReadFile(p.ResolveLocalPath(file))
			if err != nil {
				return "", fmt.Errorf("gitops binding %s: %w", name, err)
			}
			return string(data), nil
		}
		res, err := resolve(v)
		if err != nil {
			return "", fmt.Errorf("gitops binding %s: %w", name, err)
		}
		return res, nil
	}
	// line is a one-line secret (a token, a webhook secret): the line break
	// that echo and editors write at the end of a file is not part of it.
	line := func(name, v string) (string, error) {
		res, err := value(name, v)
		if strings.HasPrefix(v, FilePrefix) {
			res = strings.TrimRight(res, "\r\n")
		}
		return res, err
	}

	for i := range bindings {
		b := &bindings[i]
		repo := *b.EffectiveRepo()
		for _, field := range []struct {
			v       *string
			oneLine bool
		}{{&repo.AuthSecret, true}, {&repo.SSHPrivateKey, false}, {&repo.KnownHosts, false}, {&repo.CACertPEM, false}} {
			read := value
			if field.oneLine {
				read = line
			}
			v, err := read(b.Name, *field.v)
			if err != nil {
				return nil, err
			}
			*field.v = v
		}
		// The copy goes into the block the binding has, whichever provider
		// it names; a binding without one (of a published stack) gets none.
		switch block, _ := b.RepoBlock(); block {
		case "forgejo":
			b.Forgejo = &repo
		case "gitea":
			b.Gitea = &repo
		case "github":
			gh := *b.GitHub
			gh.RepoConfig = repo
			b.GitHub = &gh
		case "gitlab":
			gl := *b.GitLab
			gl.RepoConfig = repo
			b.GitLab = &gl
		}
		if b.Webhook != nil {
			w := *b.Webhook
			v, err := line(b.Name, w.SecretKey)
			if err != nil {
				return nil, err
			}
			w.SecretKey = v
			b.Webhook = &w
		}
		if b.Verify != nil {
			v := *b.Verify
			v.PublicKeys = make([]string, len(b.Verify.PublicKeys))
			for j, key := range b.Verify.PublicKeys {
				res, err := value(b.Name, key)
				if err != nil {
					return nil, err
				}
				v.PublicKeys[j] = res
			}
			b.Verify = &v
		}
		// A value resolve changed is a secret: the run redacts it from
		// the outputs and the plan it reports.
		var secrets []string
		values, err := resolveTree(b.Values, func(v string) (string, error) {
			res, err := resolve(v)
			if err == nil && res != v && res != "" {
				secrets = append(secrets, res)
			}
			return res, err
		})
		if err != nil {
			return nil, fmt.Errorf("gitops binding %s values: %w", b.Name, err)
		}
		if b.WrittenValues == nil {
			b.WrittenValues = b.Values
		}
		b.Values, _ = values.(map[string]any)
		b.SecretValues = secrets
	}
	return bindings, nil
}

func resolveTree(v any, resolve func(string) (string, error)) (any, error) {
	switch t := v.(type) {
	case string:
		return resolve(t)
	case map[string]any:
		if t == nil {
			return t, nil
		}
		res := make(map[string]any, len(t))
		for k, e := range t {
			x, err := resolveTree(e, resolve)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			res[k] = x
		}
		return res, nil
	case []any:
		res := make([]any, len(t))
		for i, e := range t {
			x, err := resolveTree(e, resolve)
			if err != nil {
				return nil, err
			}
			res[i] = x
		}
		return res, nil
	}
	return v, nil
}

// GeneratedForm returns the first generated value or NKey
// (!generate:, !nkey-seed:, !nkey-public:) in a tree of values, "" when it
// has none: they are read from the state directory of a plan, which a
// binding outside a plan (the watch block of a workbook) does not have.
func GeneratedForm(v any) string {
	switch t := v.(type) {
	case string:
		for _, p := range []string{GeneratePrefix, NKeySeedPrefix, NKeyPublicPrefix} {
			if strings.HasPrefix(t, p) {
				return t
			}
		}
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(t)) {
			if f := GeneratedForm(t[k]); f != "" {
				return f
			}
		}
	case []any:
		for _, e := range t {
			if f := GeneratedForm(e); f != "" {
				return f
			}
		}
	}
	return ""
}

var reflectBinding = reflect.TypeFor[GitOpsBinding]()

// ResolveGitOps resolves the secrets of bindings and notifications that are
// not part of a plan (the watch block of norca-workbook.hcl) as the plan's do:
// baseDir is where their !file: paths are relative to.
func ResolveGitOps(baseDir string, bindings []GitOpsBinding, notifications []GitOpsNotification, resolve func(string) (string, error)) ([]GitOpsBinding, []GitOpsNotification, error) {
	p := &DeploymentPlan{
		GitOps:  &GitOpsConfig{Enabled: true, Binding: bindings, Notification: notifications},
		baseDir: baseDir,
	}
	resolved, err := p.ResolvedGitOpsBindings(resolve)
	if err != nil {
		return nil, nil, err
	}
	notes, err := p.ResolvedGitOpsNotifications(resolve)
	if err != nil {
		return nil, nil, err
	}
	return resolved, notes, nil
}
