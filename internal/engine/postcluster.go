// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// resolveValue resolves a value of a secret item or of a GitOps binding: an
// encrypted value, a generated value or NKey, or (fileOK) "@path".
func (r *Runner) resolveValue(v string, fileOK bool) (string, error) {
	res, err := r.valueOf(v, fileOK)
	if r.reading != nil && err == nil && res != v {
		r.reading.keepSecret(res)
	}
	return res, err
}

func (r *Runner) valueOf(v string, fileOK bool) (string, error) {
	// The generated forms by the one resolver gitops run and the daemon
	// use too; apply makes what is not made yet.
	if res, ok, err := r.store.Generated(v, true); ok {
		return res, err
	}
	switch {
	case fileOK && strings.HasPrefix(v, config.AtFilePrefix):
		file, ok := config.ValueFile(v)
		if !ok { // "@@...": a literal value with one "@" less
			return config.UnescapeValue(v), nil
		}
		data, err := os.ReadFile(r.plan.ResolveLocalPath(file))
		return string(data), err
	}
	return r.resolveSecret(v)
}

// resolveValues resolves the strings of the values tree of a GitOps binding
// into a copy.
func (r *Runner) resolveValues(v any) (any, error) {
	switch t := v.(type) {
	case string:
		return r.resolveValue(t, false)
	case map[string]any:
		res := make(map[string]any, len(t))
		for k, e := range t {
			x, err := r.resolveValues(e)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			res[k] = x
		}
		return res, nil
	case []any:
		res := make([]any, len(t))
		for i, e := range t {
			x, err := r.resolveValues(e)
			if err != nil {
				return nil, err
			}
			res[i] = x
		}
		return res, nil
	}
	return v, nil
}

// marker returns the stored digest of an object the deployer wrote, and a
// function that records a new one. A run that only reads records nothing.
func (r *Runner) marker(kind, key string) (string, func(string)) {
	sum := sha256.Sum256([]byte(key))
	path := r.store.Path(filepath.Join(kind, hex.EncodeToString(sum[:8])+".sha256"))
	prev, _ := os.ReadFile(path)
	return strings.TrimSpace(string(prev)), func(digest string) {
		if r.reading != nil {
			return
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err == nil {
			_ = os.WriteFile(path, []byte(digest+"\n"), 0600)
		}
	}
}

// regionMarker is marker for an object that the plan of each region writes
// into its own cluster (ACL policies, node pools, namespaces): the key holds
// the region of the plan. The plans of several regions may share a
// directory, and so the deployer's state (doc/multi-region.md): what the
// plan of one region wrote must not skip the write of another.
func (r *Runner) regionMarker(kind, name string) (string, func(string)) {
	return r.marker(kind, r.plan.Metadata.Region+"|"+name)
}

func digest(v any) string {
	data, _ := json.Marshal(v)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// aclPolicyBody is the body of the request that writes a policy.
func (r *Runner) aclPolicyBody(pol *config.ACLPolicyConfig) (map[string]any, error) {
	rules, err := r.plan.PolicyRules(pol)
	if err != nil {
		return nil, fmt.Errorf("ACL policy %s: %w", pol.Name, err)
	}
	body := map[string]any{"Name": pol.Name, "Description": pol.Description, "Rules": rules}
	if j := pol.Job; j != nil {
		body["JobACL"] = map[string]string{"Namespace": j.Namespace, "JobID": j.JobID, "Group": j.Group, "Task": j.Task}
	}
	return body, nil
}

// applyACLPolicies creates or updates the policies of security.acl.policies.
func (r *Runner) applyACLPolicies(first *target, token string) error {
	acl := r.plan.Security.ACL
	if acl == nil || len(acl.Policies) == 0 {
		return nil
	}
	if token == "" {
		r.printf("    [WARN] No management token: %d ACL polic(ies) not applied\n", len(acl.Policies))
		return nil
	}
	cli := first.cli(r, token)
	for i := range acl.Policies {
		pol := &acl.Policies[i]
		body, err := r.aclPolicyBody(pol)
		if err != nil {
			return err
		}
		d := digest(body)
		prev, save := r.regionMarker("acl-policies", pol.Name)
		if prev == d {
			r.printf("    ACL policy %s unchanged (skipped)\n", pol.Name)
			continue
		}
		data, _ := json.Marshal(body)
		if status, out, err := cli.api(writes, "POST", "/v1/acl/policy/"+url.PathEscape(pol.Name), data); err != nil || status != 200 {
			return apiError(fmt.Sprintf("ACL policy %s", pol.Name), status, out, err)
		}
		save(d)
		r.printf("    [OK] ACL policy %s applied\n", pol.Name)
	}
	return nil
}

func bootstrapLabel(b *config.BootstrapSecret) string {
	return fmt.Sprintf("%s %s/%s", b.Type, b.Namespace, b.Path)
}

// bootstrapBody is the body of the request that writes a secret or a Variable,
// and its items. In a run that only reads the error is state.ErrReadOnly only when
// nothing else is wrong with an item.
func (r *Runner) bootstrapBody(b *config.BootstrapSecret) (map[string]any, map[string]string, error) {
	items := map[string]string{}
	var unmade error
	for _, k := range slices.Sorted(maps.Keys(b.Items)) {
		val, err := r.resolveValue(b.Items[k], true)
		if err != nil {
			err = fmt.Errorf("%s item %s: %w", bootstrapLabel(b), k, err)
			if !errors.Is(err, state.ErrReadOnly) {
				return nil, nil, err
			}
			if unmade == nil {
				unmade = err
			}
		}
		items[k] = val
	}
	if unmade != nil {
		return nil, nil, unmade
	}
	if b.Type == config.SecretTypeVariable {
		return map[string]any{"Namespace": b.Namespace, "Path": b.Path, "Items": items}, items, nil
	}
	return map[string]any{"Items": items}, items, nil
}

// bootstrapMarker is per region: the plans of several regions may share a
// directory, and so the deployer's state (doc/multi-region.md).
func (r *Runner) bootstrapMarker(b *config.BootstrapSecret) (string, func(string)) {
	return r.marker("secrets", r.plan.Metadata.Region+"|"+b.Type+"|"+b.Namespace+"|"+b.Path)
}

// bootstrapSecrets writes the secrets and Variables of secrets.bootstrap.
// Without overwrite an entry is only created (check-and-set with index 0:
// an existing secret or Variable is left as it is, e.g. after a rotation);
// with overwrite a new version is written when the items in the plan
// changed since the last apply.
func (r *Runner) bootstrapSecrets(first *target, token string) error {
	s := r.plan.Secrets
	if s == nil || len(s.Bootstrap) == 0 {
		return nil
	}
	if acl := r.plan.Security.ACL; acl != nil && acl.Enabled && token == "" {
		r.printf("    [WARN] No management token: %d bootstrap secret(s) not written\n", len(s.Bootstrap))
		return nil
	}
	cli := first.cli(r, token)
	skipped := 0
	for i := range s.Bootstrap {
		b := &s.Bootstrap[i]
		if b.Type == config.SecretTypeSecret && s.Store == config.SecretStoreExternal {
			skipped++
			continue
		}
		label := bootstrapLabel(b)
		body, items, err := r.bootstrapBody(b)
		if err != nil {
			return err
		}
		endpoint := "/v1/secret/" + b.Path
		if b.Type == config.SecretTypeVariable {
			endpoint = "/v1/var/" + b.Path
		}
		query := url.Values{"namespace": {b.Namespace}}
		d := digest(body)
		prev, save := r.bootstrapMarker(b)
		if b.Overwrite && prev == d {
			r.printf("    %s unchanged (skipped)\n", label)
			continue
		}
		if !b.Overwrite {
			query.Set("cas", "0")
		}
		data, _ := json.Marshal(body)
		look := lookAtVariable(b.Namespace, b.Path)
		if b.Type != config.SecretTypeVariable {
			look = fmt.Sprintf("norca secret info -namespace=%s %s", b.Namespace, b.Path)
		}
		status, out, err := cli.writeSecret(secretWrite{label: label, path: endpoint + "?" + query.Encode(), body: data,
			secrets: slices.Collect(maps.Values(items)), look: look})
		switch {
		case err != nil:
			return err
		case status == 409 && !b.Overwrite:
			r.printf("    %s exists (kept)\n", label)
		case status != 200:
			return fmt.Errorf("%s: %s", label, out)
		default:
			save(d)
			r.printf("    [OK] %s written\n", label)
		}
	}
	if skipped > 0 {
		r.printf("    secrets.store is external: %d secret(s) of the built-in store skipped (set them up in the external store)\n", skipped)
	}
	return nil
}

// withoutValue takes a value out of the answer of an API, as it is and as JSON has it: a key has
// line breaks there. An error in JSON can have the JSON of a request in it, which is encoded twice.
func withoutValue(out, value string) string {
	encoded := func(s string, html bool) string {
		var buf strings.Builder
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(html)
		_ = enc.Encode(s) // a string can always be encoded
		text := strings.TrimSuffix(buf.String(), "\n")
		return text[1 : len(text)-1]
	}
	for _, html := range []bool{true, false} {
		once := encoded(value, html)
		for _, form := range []string{encoded(once, html), once} {
			out = strings.ReplaceAll(out, form, redactedToken)
		}
	}
	return strings.ReplaceAll(out, value, redactedToken)
}

func nodePoolBody(np *config.NodePoolConfig) map[string]any {
	return map[string]any{"Name": np.Name, "Description": np.Description, "Meta": np.Meta}
}

// applyNodePools creates or updates the node pools of the plan (description
// and meta). A pool that a node names is created anyway when the node
// registers; this sets its description.
func (r *Runner) applyNodePools(first *target, token string) error {
	pools := r.plan.NodePools
	if len(pools) == 0 {
		return nil
	}
	if acl := r.plan.Security.ACL; acl != nil && acl.Enabled && token == "" {
		r.printf("    [WARN] No management token: %d node pool(s) not applied\n", len(pools))
		return nil
	}
	cli := first.cli(r, token)
	for _, np := range pools {
		body := nodePoolBody(&np)
		d := digest(body)
		prev, save := r.regionMarker("node-pools", np.Name)
		if prev == d {
			r.printf("    Node pool %s unchanged (skipped)\n", np.Name)
			continue
		}
		data, _ := json.Marshal(body)
		if status, out, err := cli.api(writes, "PUT", "/v1/node/pools", data); err != nil || status != 200 {
			return apiError(fmt.Sprintf("node pool %s", np.Name), status, out, err)
		}
		save(d)
		r.printf("    [OK] Node pool %s applied\n", np.Name)
	}
	return nil
}

func namespaceDigest(ns *config.EnsuredNamespace) string {
	return digest(map[string]any{"Name": ns.Name, "Description": ns.Description, "Meta": ns.Meta, "Implicit": ns.Implicit})
}

// applyNamespaces creates the namespaces the secrets and the releases need:
// norca-system, the namespace of the operator modules, and those of the plan.
// A namespace is looked up only when its entry changed since the last apply.
// A missing one is created. An existing one is left as it is when its
// description and meta are the plan's, and for norca-system when the plan
// does not list it; otherwise its description and meta are set to the
// plan's, and its other settings (quota, capabilities, node pools) are kept.
// The deployer never deletes a namespace.
func (r *Runner) applyNamespaces(first *target, token string) error {
	namespaces := r.plan.EnsuredNamespaces()
	if acl := r.plan.Security.ACL; acl != nil && acl.Enabled && token == "" {
		r.printf("    [WARN] No management token: %d namespace(s) not applied\n", len(namespaces))
		return nil
	}
	// The reads and the writes go to the local agent of the first server,
	// in the region of the plan, which holds the indexes the check-and-set
	// compares.
	cli := first.cli(r, token)
	for _, ns := range namespaces {
		d := namespaceDigest(&ns)
		prev, save := r.regionMarker("namespaces", ns.Name)
		if prev == d {
			r.printf("    Namespace %s unchanged (skipped)\n", ns.Name)
			continue
		}
		result, err := r.applyNamespace(cli, &ns)
		if err != nil {
			return err
		}
		save(d)
		if result == "kept" {
			r.printf("    Namespace %s exists (kept)\n", ns.Name)
		} else {
			r.printf("    [OK] Namespace %s %s\n", ns.Name, result)
		}
	}
	return nil
}

// namespaceAttempts bounds the read-decide-write rounds of one namespace
// whose check-and-set write keeps conflicting with other writers.
const namespaceAttempts = 3

// applyNamespace reads the namespace and writes it when it is missing or
// differs from the plan, and returns "kept", "created" or "updated". The
// write is a check-and-set (?cas=0 for a create, ?cas=<ModifyIndex read>
// for an update): a namespace created or changed by somebody else between
// the read and the write answers 409, and the namespace is read and decided
// again instead of being overwritten.
func (r *Runner) applyNamespace(cli *remoteCLI, ns *config.EnsuredNamespace) (string, error) {
	what := "namespace " + ns.Name
	path := "/v1/namespace/" + url.PathEscape(ns.Name)
	for attempt := 1; ; attempt++ {
		status, out, err := cli.api(reads, "GET", path, nil)
		if err != nil || (status != 200 && status != 404) {
			return "", apiError(what, status, out, err)
		}
		body := map[string]any{"Name": ns.Name, "Description": ns.Description, "Meta": ns.Meta}
		var index uint64
		verb := "created"
		if status == 200 {
			var live map[string]any
			if err := json.Unmarshal([]byte(out), &live); err != nil {
				return "", fmt.Errorf("%s: %w", what, err)
			}
			if ns.Implicit || namespaceMatches(live, &ns.NamespaceConfig) {
				return "kept", nil
			}
			var idx struct{ ModifyIndex uint64 }
			if err := json.Unmarshal([]byte(out), &idx); err != nil {
				return "", fmt.Errorf("%s: %w", what, err)
			}
			if idx.ModifyIndex == 0 {
				return "", fmt.Errorf("%s: the answer has no ModifyIndex for the check-and-set write: %s", what, strings.TrimSpace(out))
			}
			// The write replaces the whole namespace: keep what the plan
			// does not describe.
			delete(live, "Hash")
			delete(live, "CreateIndex")
			delete(live, "ModifyIndex")
			live["Description"], live["Meta"] = ns.Description, ns.Meta
			body, verb, index = live, "updated", idx.ModifyIndex
		}
		data, err := json.Marshal(body)
		if err != nil {
			return "", fmt.Errorf("%s: %w", what, err)
		}
		status, out, err = cli.api(writes, "PUT", path+"?cas="+strconv.FormatUint(index, 10), data)
		switch {
		case err != nil || (status != 200 && status != 409):
			return "", apiError(what, status, out, err)
		case status == 409 && attempt >= namespaceAttempts:
			return "", fmt.Errorf("%s: still changed by another writer after %d check-and-set attempts, run apply again: %s",
				what, namespaceAttempts, strings.TrimSpace(out))
		case status == 409:
			r.printf("    Namespace %s changed since it was read (check-and-set conflict), reading it again\n", ns.Name)
			continue
		}
		return verb, nil
	}
}

// namespaceMatches reports whether a namespace as the API returned it has
// the description and the meta of the plan.
func namespaceMatches(live map[string]any, want *config.NamespaceConfig) bool {
	if desc, _ := live["Description"].(string); desc != want.Description {
		return false
	}
	meta, _ := live["Meta"].(map[string]any)
	if len(meta) != len(want.Meta) {
		return false
	}
	for k, v := range want.Meta {
		if s, ok := meta[k].(string); !ok || s != v {
			return false
		}
	}
	return true
}

// workbookBindingSkipped is what an apply and a plan say about a workbook binding.
const workbookBindingSkipped = "an apply skips a workbook binding; gitops daemon or gitops run applies it"

// deployGitOps runs the GitOps bindings: every apply fetches the stack of
// each and has the servers plan it. They compare it with the releases of
// the cluster, so the deployer keeps no marker: a stack that is in sync is
// left alone, another is applied (or, by its policy, only planned). A whole
// workbook is left to the commands that run bindings only. A binding that is
// paused, at a rejected version or outside its change window is left out, as the
// daemon does it.
func (r *Runner) deployGitOps(first *target, token string) error {
	var bindings []config.GitOpsBinding
	for _, b := range r.plan.AllGitOpsBindings() {
		if b.IsTree() {
			r.printf("    GitOps binding %s: %s\n", b.Name, workbookBindingSkipped)
			continue
		}
		bindings = append(bindings, b)
	}
	if len(bindings) == 0 {
		return nil
	}
	if r.plan.Security.ACL != nil && r.plan.Security.ACL.Enabled && token == "" {
		r.printf("    [WARN] No management token: %d GitOps binding(s) not run\n", len(bindings))
		return nil
	}
	cli := first.cli(r, token)
	if cli.isWindows() {
		return fmt.Errorf("gitops: a stack can't be sent through a Windows server; run the first master on Linux or use gitops run")
	}
	runner := gitops.Runner{Client: remoteAPI{cli: cli}, Sources: r.riggerSources(), Report: func(e gitops.Event) {
		r.printf("    [%s] %s\n", e.Phase, e.Details)
	}}

	// state is the status of a binding, and whether the apply runs it. It says
	// why it does not.
	state := func(b *config.GitOpsBinding) (*gitops.BindingStatus, bool, error) {
		st, held, err := r.bindingState(r.abortCtx(), &runner, b)
		if err == nil && held != "" {
			r.printf("    GitOps binding %s is left out: %s\n", b.Name, held)
		}
		return st, held == "", err
	}
	// Only the secrets of the ones that run are read: those of the others may be
	// on the machine of the daemon only.
	var runs []config.GitOpsBinding
	var statuses []*gitops.BindingStatus
	for i := range bindings {
		st, run, err := state(&bindings[i])
		if err != nil {
			return err
		}
		if run {
			runs, statuses = append(runs, bindings[i]), append(statuses, st)
		}
	}
	runs, _, err := config.ResolveGitOps(r.plan.BaseDir(), runs, nil, r.resolveSecret)
	if err != nil {
		return err
	}

	for i := range runs {
		b, st := &runs[i], statuses[i]
		if i > 0 {
			// The runs before it take their time, in which somebody may pause it.
			var run bool
			if st, run, err = state(b); err != nil {
				return err
			} else if !run {
				continue
			}
		}
		resolved, err := r.resolveValues(b.Values)
		if err != nil {
			return fmt.Errorf("gitops binding %s: values: %w", b.Name, err)
		}
		values, _ := resolved.(map[string]any)

		if err := gitops.CheckBinding(b); err != nil {
			return err
		}
		source := gitops.BindingSource(b)
		if ref := gitops.Following(b, st); ref != "" {
			source += ", " + ref
		}
		r.printf("    Running the GitOps binding %s (%s, %s, mode %s)...\n",
			b.Name, b.EffectiveProvider(), source, b.Mode())
		// The errors of a run name the binding, the stack, the commit and
		// the operation.
		opts := gitops.FollowOptions(b, st)
		res, err := runner.Run(r.abortCtx(), b, opts, values)
		if err != nil {
			return gitops.ExplainGone(r.abortCtx(), b, st, opts, err)
		}
		r.printf("    [OK] GitOps binding %s: %s\n", b.Name, res)
	}

	return nil
}

// bindingState reads the status of a binding, and says why an apply leaves the
// binding out, "" when it runs it.
func (r *Runner) bindingState(ctx context.Context, runner *gitops.Runner, b *config.GitOpsBinding) (*gitops.BindingStatus, string, error) {
	st, err := runner.LoadStatus(ctx, b)
	if err != nil {
		return nil, "", err
	}
	st, err = runner.AsDecided(ctx, b, st)
	if err != nil {
		r.printf("    [WARN] GitOps binding %s: %v. The apply goes by the status of the binding, which may not have a rejection yet\n", b.Name, err)
	}
	held, err := st.LeftOut(b, time.Now(), func() (string, error) { return r.bindingHead(ctx, runner, b, st) })
	return st, held, err
}

// bindingHead is the commit that an apply takes of a binding, whose secrets are
// not resolved yet.
func (r *Runner) bindingHead(ctx context.Context, runner *gitops.Runner, b *config.GitOpsBinding, st *gitops.BindingStatus) (string, error) {
	resolved, _, err := config.ResolveGitOps(r.plan.BaseDir(), []config.GitOpsBinding{*b}, nil, r.resolveSecret)
	if err != nil {
		return "", err
	}
	if r.reading != nil {
		// One of a file is not decrypted, so nobody has noted it yet.
		r.reading.keepSecret(resolved[0].EffectiveRepo().AuthSecret)
	}
	opts := gitops.FollowOptions(&resolved[0], st)
	head, err := runner.Head(ctx, &resolved[0], opts)
	if err != nil {
		return "", fmt.Errorf("gitops binding %s: %w", b.Name, gitops.ExplainGone(ctx, b, st, opts, err))
	}
	return head, nil
}

// remoteAPI calls the cluster through the CLI of a server. A call that has
// started is not cut by its context; one is not started with a done one.
type remoteAPI struct {
	cli *remoteCLI
	// reads names the requests that only read, for a plan: some of them are a
	// PUT or a POST. Without it each one counts as a write, which a preview
	// refuses.
	reads func(method, path string) bool
}

func (a remoteAPI) API(ctx context.Context, method, path string, body []byte) (int, string, error) {
	if err := ctx.Err(); err != nil {
		return 0, "", err
	}
	acc := writes
	if a.reads != nil && a.reads(method, path) {
		acc = reads
	}
	status, out, err := a.cli.api(acc, method, path, body)
	if err != nil && body != nil { // a stack can have secrets among its values
		return status, "", withoutAnswer(out, err)
	}
	return status, out, err
}
