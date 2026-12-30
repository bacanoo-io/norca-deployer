// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/tree"
	"github.com/bacanoo-io/norca-deployer/internal/values"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/module"
)

// riggerStack is the stack of the rigger section as the servers get it.
type riggerStack struct {
	*rigger.Stack
	dir       string
	archive   []byte
	values    map[string]any
	sensitive []string
}

// localError is one of the plan and its files: the next run has it too, whatever the
// sources of the stack answer.
type localError struct{ err error }

func (e *localError) Error() string { return e.err.Error() }
func (e *localError) Unwrap() error { return e.err }

// loadRiggerStack packs the stack of the plan with its values. A run that only
// reads works in its temporary directory.
func (r *Runner) loadRiggerStack(ctx context.Context) (*riggerStack, error) {
	rc, packer := r.plan.Rigger, r.riggerPacker()

	dir, err := r.riggerStackDir(rc.StackDir, rc.Stack)
	if err != nil {
		return nil, &localError{err}
	}

	// A stack written in the plan has its lock in the state of the
	// deployer: a sync keeps its versions from one apply to the next.
	if rc.Stack != "" {
		if err := syncRiggerLock(ctx, packer, dir); err != nil {
			return nil, err
		}
	}

	archive, warnings, err := r.packRiggerStack(ctx, packer, dir, rc.Stack != "")
	if err != nil {
		return nil, fmt.Errorf("rigger: %s: %w", dir, err)
	}

	for _, w := range warnings {
		r.printf("    [WARN] %s\n", w)
	}

	// The package as the servers load it: the name, the namespace, the
	// region and the variables of the stack.
	stack, err := gitops.LoadPackage(ctx, archive)
	if err != nil {
		return nil, fmt.Errorf("rigger: %s: %w", dir, err)
	}

	values, sensitive, err := r.riggerValues(rc, stack.Variables())
	if err != nil {
		return nil, &localError{err}
	}

	return &riggerStack{stack, dir, archive, values, sensitive}, nil
}

// run is the run of the stack.
func (s *riggerStack) run(r *Runner) *gitops.StackRun {
	return &gitops.StackRun{
		Label:     "the Rigger stack " + s.Name(),
		Namespace: s.Namespace(),
		Region:    s.NamedRegion(),
		Package:   s.archive,
		Values:    s.values,
		Sensitive: s.sensitive,
		Prune:     r.plan.Rigger.Prune,
		Adopt:     r.Adopt,
		AdoptFlag: ApplyAdoptFlag,
	}
}

// deployRigger applies the stack of the rigger section once the cluster is
// up, after the secrets and the node scaling Variables its releases may
// read. The deployer packs the stack with the Rigger library of Norca, as
// norca rigger stack apply packs it, and sends the package to the servers
// through the CLI of the first server; the servers evaluate it, apply it as
// an operation, and the deployer follows the operation to its end. What is
// unchanged Rigger decides from the releases of the cluster, so the
// deployer keeps no marker for it.
func (r *Runner) deployRigger(first *target, token string) error {
	rc := r.plan.Rigger
	// A section of GitOps bindings only has no stack of the plan.
	if rc == nil || !rc.HasStack() {
		return r.store.ForgetEndedRestore(r.plan.Metadata.Region) // nothing waits for the user
	}
	if waits, err := r.stackWaits(); err != nil {
		return err
	} else if waits && !r.AfterRestore {
		r.printf("    The Rigger stack is left out: %s\n", stackWaitsText)
		return nil
	}

	if r.plan.Security.ACL != nil && r.plan.Security.ACL.Enabled && token == "" {
		r.printf("    [WARN] No management token: the Rigger stack is not applied\n")

		return nil
	}

	cli := first.cli(r, token)
	if cli.isWindows() {
		return errors.New("rigger: a stack can't be sent through a Windows server; run the first master on Linux")
	}

	ctx := r.abortCtx()

	stack, err := r.loadRiggerStack(ctx)
	if err != nil {
		return err
	}

	client := remoteAPI{cli: cli}

	if err := r.waitForServers(ctx, client); err != nil {
		return err
	}

	// The servers fetch the modules of a registry only from what they
	// synced of it.
	for _, name := range rc.SyncRegistries {
		r.printf("    Syncing the Rigger registry %s...\n", name)

		if err := gitops.SyncRegistry(ctx, client, name, stack.NamedRegion()); err != nil {
			return fmt.Errorf("rigger: %w", err)
		}
	}

	runner := gitops.Runner{Client: client, Report: func(e gitops.Event) {
		r.printf("    [%s] %s\n", e.Phase, e.Details)
	}}

	r.printf("    Applying the Rigger stack %s (%s)...\n", stack.Name(), stack.dir)

	res, err := runner.Sync(ctx, stack.run(r))
	if err != nil {
		return err
	}

	r.printf("    [OK] Rigger stack %s: %s\n", stack.Name(), res)

	return r.store.ForgetEndedRestore(r.plan.Metadata.Region)
}

// stackWaitsText says why an apply leaves the stack of the plan out after a restore.
const stackWaitsText = "a restore brought the releases of its backup back, and the stack of the plan can be newer. " +
	"`norca-deployer plan` shows what it changes, and `norca-deployer apply --after-restore` applies it"

// stackWaits says whether the stack of the plan waits for the user since a restore.
func (r *Runner) stackWaits() (bool, error) {
	ended, err := r.store.EndedRestore(r.plan.Metadata.Region)
	return ended != "", err
}

// ApplyAdoptFlag is the flag of norca-deployer apply that takes over for
// one apply (Runner.Adopt): a refused take-over of the rigger and the
// workbook stages names it.
const ApplyAdoptFlag = "norca-deployer apply --adopt"

// waitForServers waits until the servers answer their API (GET
// /v1/regions), for the health timeout of the plan at most: the stack goes
// to them.
func (r *Runner) waitForServers(ctx context.Context, client gitops.APIClient) error {
	timeout := time.Duration(r.plan.Upgrade.HealthTimeout) * time.Second
	deadline := time.Now().Add(timeout)

	for {
		if _, err := gitops.ServersRegion(ctx, client); err == nil {
			return nil
		}

		if !time.Now().Before(deadline) {
			return fmt.Errorf("the servers did not answer within %s: the Rigger stack runs after the cluster is up", timeout)
		}

		if err := sleep(ctx, healthPollInterval); err != nil {
			return fmt.Errorf("rigger: waiting for the servers: %w", err)
		}
	}
}

// riggerSources are where the stacks of an apply fetch their sources: into
// the cache of the state directory, kept between applies, with the
// credentials the rigger program takes from the environment and from the
// person who applies. A run that only reads has a cache of its own.
func (r *Runner) riggerSources() gitops.Sources {
	if r.reading != nil {
		return gitops.PersonalSources(filepath.Join(r.reading.dir, "rigger"))
	}

	return gitops.PersonalSources(filepath.Join(r.store.CacheDir(), "rigger"))
}

// riggerPacker is the packer of the stacks of an apply.
func (r *Runner) riggerPacker() *gitops.Packer {
	return gitops.NewPacker(r.riggerSources())
}

// packRiggerStack packs the stack in dir. A stack of stack_dir is packed
// from the Git checkout that holds the plan, or the directory of the plan
// (tree.StackRootIn), so that its local modules may sit beside it
// (../modules); no link leads a read out of that root. A stack written in
// the plan (inline) has no files but its own.
func (r *Runner) packRiggerStack(ctx context.Context, packer *gitops.Packer, dir string, inline bool) ([]byte, []string, error) {
	root, rel := dir, "."

	if !inline {
		var err error
		if root, rel, err = tree.StackRootIn(r.plan.BaseDir(), dir); err != nil {
			return nil, nil, err
		}
	}

	fsRoot, err := os.OpenRoot(root)
	if err != nil {
		return nil, nil, err
	}
	defer fsRoot.Close()

	return packer.PackDir(ctx, fsRoot.FS(), rel)
}

// syncRiggerLock writes the lock file of the stack in dir, a stack written
// in the plan, as norca rigger stack sync writes it: the versions of its
// lock file stay, the others are resolved.
func syncRiggerLock(ctx context.Context, packer *gitops.Packer, dir string) error {
	lock, err := packer.SyncLock(ctx, os.DirFS(dir), ".")
	if err != nil {
		return fmt.Errorf("rigger: %s: %w", dir, err)
	}

	if err := os.WriteFile(filepath.Join(dir, riggerLockFile), lock, 0o600); err != nil {
		return fmt.Errorf("rigger: the lock file of the stack: %w", err)
	}

	return nil
}

// riggerValues are the values of the variables of the stack: those of the
// values files in their order, the nodes of the inventory (pass_nodes) and
// vars, a later one winning per variable; and the texts of those of the
// sensitive variables, which the outputs of the run must not show.
func (r *Runner) riggerValues(rc *config.RiggerConfig, vars []module.Variable) (map[string]any, []string, error) {
	out := map[string]any{}

	for _, f := range rc.Values {
		path := r.plan.ResolveLocalPath(f)

		data, err := os.ReadFile(path)
		if err != nil {
			return nil, nil, fmt.Errorf("rigger: values: %w", err)
		}

		vals, err := values.ParseVars(data, path)
		if err != nil && r.reading != nil {
			// The error may quote the file, whose secrets nobody knows then.
			err = fmt.Errorf("%s is no file of values; an apply says why", path)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("rigger: values: %w", err)
		}

		maps.Copy(out, vals)
	}

	nodes, err := r.riggerNodes(rc)
	if err != nil {
		return nil, nil, err
	}

	if nodes != nil {
		out[config.RiggerNodesVar] = nodes
	}

	types := make(map[string]string, len(vars))
	for _, v := range vars {
		types[v.Name] = v.Type
	}

	for _, name := range slices.Sorted(maps.Keys(rc.Vars)) {
		v, err := varValue(rc.Vars[name], types[name])
		if err != nil {
			return nil, nil, fmt.Errorf("rigger: vars: %s: %w", name, err)
		}

		out[name] = v
	}

	if r.reading != nil {
		for _, v := range vars {
			if v.Sensitive {
				r.reading.keepSecret(textsOf(out[v.Name])...)
			}
		}
		for name, v := range out {
			if secretNameRe.MatchString(name) {
				r.reading.keepSecret(textsOf(v)...)
			}
		}
	}

	var sensitive []string

	for _, v := range vars {
		if text, ok := out[v.Name].(string); ok && v.Sensitive && text != "" {
			sensitive = append(sensitive, text)
		}
	}

	return out, sensitive, nil
}

// textsOf are the texts and the numbers in a value of a variable.
func textsOf(v any) []string {
	var res []string
	switch t := v.(type) {
	case string:
		res = append(res, t)
	case float64:
		res = append(res, strconv.FormatFloat(t, 'f', -1, 64))
	case int, int64, uint64, json.Number:
		res = append(res, fmt.Sprint(t))
	case []any:
		for _, e := range t {
			res = append(res, textsOf(e)...)
		}
	case map[string]any:
		for _, e := range t {
			res = append(res, textsOf(e)...)
		}
	}
	return res
}

// varValue is the value of a text of vars for a variable of the type typ,
// as norca rigger reads a --var: the text itself for a string, a number and
// a bool, which the servers convert; an HCL expression for another type
// (list(string), map(number), ...); for a type the stack leaves open (any)
// or a name that is no variable, the expression when the text is written
// as its value, else the text.
func varValue(text, typ string) (any, error) {
	switch typ {
	case "string", "number", "bool":
		return text, nil
	}

	expr, diags := hclsyntax.ParseExpression([]byte(text), "vars", hcl.InitialPos)
	if diags.HasErrors() {
		return text, nil
	}

	v, diags := expr.Value(nil)
	if diags.HasErrors() {
		return text, nil
	}

	if (typ == "" || typ == "any") && !writtenAs(v, text) {
		return text, nil
	}

	raw, err := ctyjson.Marshal(v, v.Type())
	if err != nil {
		return nil, err
	}

	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}

	return out, nil
}

// writtenAs reports whether text is how the value v is written: a number
// that reads back as other text (007, 1e3) stays a text. True for a value
// that is not a number.
func writtenAs(v cty.Value, text string) bool {
	if v.IsNull() || v.Type() != cty.Number {
		return true
	}

	s, err := convert.Convert(v, cty.String)

	return err == nil && s.AsString() == text
}

// riggerLockFile is the lock file of a stack, next to its stack.hcl.
const riggerLockFile = "rigger.lock.hcl"

// riggerStackDir is the directory of the stack: the one of the plan, or for
// a stack written in the plan a directory of the state with its stack.hcl. A run
// that only reads has it in its temporary directory, with a copy of the lock file.
//
// It is absolute and has a stack.hcl: a directory of the plan that is
// missing is named in the error, before anything is packed.
//
// The directory of the plan is not in it. Every file of the directory of a
// stack goes to the servers in its package, and next to the plan are the
// keys of the cluster (certs/).
func (r *Runner) riggerStackDir(stackDir, stack string) (string, error) {
	if stackDir != "" {
		dir, err := filepath.Abs(r.plan.ResolveLocalPath(stackDir))
		if err != nil {
			return "", err
		}

		if info, err := os.Stat(filepath.Join(dir, "stack.hcl")); err != nil || !info.Mode().IsRegular() {
			return "", fmt.Errorf("rigger: %s is not the directory of a stack: it has no stack.hcl", dir)
		}

		base, err := filepath.Abs(r.plan.BaseDir())
		if err != nil {
			return "", err
		}

		if rel, err := filepath.Rel(dir, base); err == nil && filepath.IsLocal(rel) {
			return "", fmt.Errorf("rigger: the stack needs a directory of its own: %s holds the plan, and all files of a stack are sent to the servers", dir)
		}

		return dir, nil
	}

	dir, err := filepath.Abs(r.store.Path("rigger-stack"))
	if err != nil {
		return "", err
	}

	var lock []byte
	if r.reading != nil {
		if lock, err = os.ReadFile(filepath.Join(dir, riggerLockFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		dir = filepath.Join(r.reading.dir, "rigger-stack")
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}

	if lock != nil {
		if err := os.WriteFile(filepath.Join(dir, riggerLockFile), lock, 0o600); err != nil { //nolint:gosec // G703: dir is the temporary directory of this run
			return "", err
		}
	}

	if err := os.WriteFile(filepath.Join(dir, "stack.hcl"), []byte(stack), 0o600); err != nil {
		return "", err
	}

	return dir, nil
}
