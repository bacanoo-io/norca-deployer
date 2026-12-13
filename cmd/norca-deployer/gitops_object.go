// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The commands of the GitOps controller reach a Binding object of the
// operator norca-gitops (gitops.norca.io/Binding) with --object
// <namespace>/<name>: over the HTTP API of the cluster, as the CLI does for
// everything else; it does not carry the operator. The gitops commands reach
// the cluster with their cluster flags, the workbook commands as the other
// workbook commands do (the region block of the startup configuration, its
// placement and proxy included).
const (
	bindingGroup = "gitops.norca.io"
	bindingKind  = "Binding"
)

// objectRef is a Binding object: its namespace and name.
type objectRef struct{ namespace, name string }

func (r objectRef) String() string { return r.namespace + "/" + r.name }

func (r objectRef) path() string {
	return "/v1/object/" + bindingGroup + "/" + bindingKind + "/" + url.PathEscape(r.name)
}

// parseObjectRef parses the value of --object.
func parseObjectRef(s string) (objectRef, error) {
	ns, name, ok := strings.Cut(s, "/")
	if !ok || ns == "" || name == "" || strings.Contains(name, "/") {
		return objectRef{}, usageError{fmt.Errorf("--object %q: want <namespace>/<name>", s)}
	}
	return objectRef{namespace: ns, name: name}, nil
}

// bindingObject is a Binding object as the API answers it, with the fields
// of the object this CLI does not touch kept as they are for the write back.
type bindingObject struct {
	raw         map[string]any
	spec        map[string]any
	status      map[string]any
	modifyIndex uint64
}

// objectAPI reads and writes Binding objects.
type objectAPI struct {
	client *gitops.HTTPClient
}

// get reads a Binding object.
func (a objectAPI) get(ctx context.Context, ref objectRef) (*bindingObject, error) {
	code, body, err := a.client.API(ctx, http.MethodGet, ref.path()+"?namespace="+url.QueryEscape(ref.namespace), nil)
	if err != nil {
		return nil, err
	}
	switch code {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, fmt.Errorf("the Binding object %s does not exist", ref)
	default:
		return nil, fmt.Errorf("reading the Binding object %s: HTTP %d: %s", ref, code, strings.TrimSpace(body))
	}
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber() // numbers of the spec are written back as they were read
	obj := &bindingObject{}
	if err := dec.Decode(&obj.raw); err != nil {
		return nil, fmt.Errorf("the Binding object %s: %w", ref, err)
	}
	obj.spec, _ = obj.raw["Spec"].(map[string]any)
	if obj.spec == nil {
		obj.spec = map[string]any{}
	}
	obj.status, _ = obj.raw["Status"].(map[string]any)
	if n, ok := obj.raw["ModifyIndex"].(json.Number); ok {
		obj.modifyIndex, _ = strconv.ParseUint(n.String(), 10, 64)
	}
	return obj, nil
}

// errObjectConflict is a write that lost the check-and-set.
var errObjectConflict = errors.New("the Binding object was modified concurrently")

// put writes the object back, if its ModifyIndex is still the one read.
func (a objectAPI) put(ctx context.Context, ref objectRef, obj *bindingObject) error {
	obj.raw["Spec"] = obj.spec
	body, err := json.Marshal(obj.raw)
	if err != nil {
		return err
	}
	q := url.Values{"namespace": {ref.namespace}, "cas": {strconv.FormatUint(obj.modifyIndex, 10)}}
	code, answer, err := a.client.API(ctx, http.MethodPut, ref.path()+"?"+q.Encode(), body)
	if err != nil {
		return err
	}
	switch code {
	case http.StatusOK:
		return nil
	case http.StatusConflict:
		return errObjectConflict
	default:
		return fmt.Errorf("writing the Binding object %s: HTTP %d: %s", ref, code, strings.TrimSpace(answer))
	}
}

// update reads the object, changes its spec and writes it back with the
// check-and-set. A conflict reads it again and retries once; then it is
// reported. A change that fails writes nothing.
func (a objectAPI) update(ctx context.Context, ref objectRef, change func(spec map[string]any) error) error {
	for attempt := 0; ; attempt++ {
		obj, err := a.get(ctx, ref)
		if err != nil {
			return err
		}
		if err := change(obj.spec); err != nil {
			return err
		}
		err = a.put(ctx, ref, obj)
		if !errors.Is(err, errObjectConflict) {
			return err
		}
		if attempt > 0 {
			return fmt.Errorf("%w (twice in a row): run the command again", err)
		}
	}
}

// bindingStatus is the status of the binding as the object holds it; a
// Binding the operator wrote no status of has an empty one.
func (o *bindingObject) bindingStatus(ref objectRef) (gitops.BindingStatus, error) {
	var st gitops.BindingStatus
	if o.status == nil {
		return st, nil
	}
	raw, err := json.Marshal(o.status)
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return st, fmt.Errorf("the status of the Binding object %s: %w", ref, err)
	}
	return st, nil
}

// binding is the binding of the object as far as a destroy of its stacks
// needs it: its name in the operator, its region, the namespace of its
// stack (a workbook Binding has none: its status names the stacks) and
// whether it is the federation Binding, whose stack is destroyed as a
// federation destroy. The repository, the keys and the policy of the spec
// are not read: this CLI does not carry the operator, and runs no Binding.
//
// A federation Binding is the Binding federation of norca-system, as for
// the operator, which runs no other object with a federation source: such
// an object is refused.
func (o *bindingObject) binding(ref objectRef) (*config.GitOpsBinding, error) {
	b := &config.GitOpsBinding{Name: ref.namespace + "." + ref.name}
	b.Region, _ = o.spec["region"].(string)
	if o.spec["workbook"] != nil {
		b.Tree = &config.GitOpsTree{}
	} else {
		b.Namespace = ref.namespace
	}
	if _, ok := o.spec["federation"]; ok {
		if ref.namespace != config.SystemNamespace || ref.name != config.FederationBinding {
			return nil, fmt.Errorf("the Binding object %s has a federation source, and a federation Binding is %s/%s: "+
				"the operator runs no other, and this one is not destroyed", ref, config.SystemNamespace, config.FederationBinding)
		}
		b.Federation = &config.GitOpsFederation{}
	}
	return b, nil
}

// statusFields are the fields of a binding's status under their JSON names.
func statusFields(st *gitops.BindingStatus) (map[string]any, error) {
	raw, err := json.Marshal(st)
	if err != nil {
		return nil, err
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	return fields, nil
}

// updateStatus reads the object, changes the status of its binding and
// writes the status back with the check-and-set, as update does for the
// spec. Only the fields change changed are written or removed: the rest of
// the status, the fields of the operator among them (the conditions, the
// hash of the spec), stays as it was read.
func (a objectAPI) updateStatus(ctx context.Context, ref objectRef, change func(st *gitops.BindingStatus)) error {
	for attempt := 0; ; attempt++ {
		obj, err := a.get(ctx, ref)
		if err != nil {
			return err
		}
		st, err := obj.bindingStatus(ref)
		if err != nil {
			return err
		}
		before, err := statusFields(&st)
		if err != nil {
			return err
		}
		change(&st)
		after, err := statusFields(&st)
		if err != nil {
			return err
		}
		status := maps.Clone(obj.status)
		if status == nil {
			status = map[string]any{}
		}
		for k := range before {
			if _, ok := after[k]; !ok {
				delete(status, k)
			}
		}
		for k, v := range after {
			if !reflect.DeepEqual(before[k], v) {
				status[k] = v
			}
		}
		err = a.putStatus(ctx, ref, status, obj.modifyIndex, false)
		if !errors.Is(err, errObjectConflict) {
			return err
		}
		if attempt+1 >= objectStatusAttempts {
			return fmt.Errorf("%w (%d times in a row)", err, objectStatusAttempts)
		}
	}
}

// objectStatusAttempts is the number of times updateStatus tries its write:
// the operator writes the status of a Binding too, and a write of the
// command comes after what it did to the cluster.
const objectStatusAttempts = 5

// errObjectForbidden is a write the token of the command has no right to.
var errObjectForbidden = errors.New("permission denied")

// putStatus replaces the status of the object, if its ModifyIndex is still
// cas. A dry run writes nothing and checks no cas: it tells whether the
// token may write the status, which is another right than the write of the
// object (write-status).
func (a objectAPI) putStatus(ctx context.Context, ref objectRef, status map[string]any, cas uint64, dryRun bool) error {
	body, err := json.Marshal(map[string]any{"Status": status})
	if err != nil {
		return err
	}
	q := url.Values{"namespace": {ref.namespace}}
	if dryRun {
		q.Set("dry_run", "true")
	} else {
		q.Set("cas", strconv.FormatUint(cas, 10))
	}
	code, answer, err := a.client.API(ctx, http.MethodPut, ref.path()+"/status?"+q.Encode(), body)
	if err != nil {
		return err
	}
	switch code {
	case http.StatusOK:
		return nil
	case http.StatusConflict:
		return errObjectConflict
	case http.StatusForbidden:
		return fmt.Errorf("writing the status of the Binding object %s: %w: HTTP %d: %s", ref, errObjectForbidden, code, strings.TrimSpace(answer))
	default:
		return fmt.Errorf("writing the status of the Binding object %s: HTTP %d: %s", ref, code, strings.TrimSpace(answer))
	}
}

// objectFlag is the --object flag of the commands that reach Binding objects.
type objectFlag struct {
	value string
}

func (f *objectFlag) register(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.value, "object", "", "A Binding object of the operator norca-gitops as <namespace>/<name>, instead of a binding of the plan or a watcher")
}

// clusterClient makes the client of the cluster a command reaches the
// Binding objects with.
type clusterClient func() (*gitops.HTTPClient, error)

func (f *objectFlag) set() bool { return f.value != "" }

// api is the object API over the client of the command.
func (f *objectFlag) api(newClient clusterClient) (objectRef, objectAPI, error) {
	ref, err := parseObjectRef(f.value)
	if err != nil {
		return ref, objectAPI{}, err
	}
	client, err := newClient()
	if err != nil {
		return ref, objectAPI{}, err
	}
	return ref, objectAPI{client: client}, nil
}

// requestTime is the value of a new sync_request or resume_request: it is
// the time of the request, so it differs from the one before it.
func requestTime() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// objectStatusJSON is the status of a Binding object as --format json prints
// it: the keys of the status of a binding (gitops.BindingStatus), the
// object, and the pause of its spec, which the operator may not have seen
// yet (the text shows it as "Spec: paused").
type objectStatusJSON struct {
	Object          string `json:"object"`
	SpecPaused      bool   `json:"spec_paused"`
	SpecPauseReason string `json:"spec_pause_reason,omitempty"`
	gitops.BindingStatus
}

// status prints the status of a Binding object as gitops status
// prints that of a binding, or as JSON (format json).
func (f *objectFlag) status(cmd *cobra.Command, newClient clusterClient, format string) error {
	ref, api, err := f.api(newClient)
	if err != nil {
		return err
	}
	obj, err := api.get(cmd.Context(), ref)
	if err != nil {
		return err
	}
	st, err := obj.bindingStatus(ref)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	paused, _ := obj.spec["paused"].(bool)
	reason, _ := obj.spec["pause_reason"].(string)
	if format == "json" {
		if st.Binding == "" {
			// The operator has written no status yet: the name it gives the
			// binding.
			st.Binding = ref.namespace + "." + ref.name
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(objectStatusJSON{Object: ref.String(), SpecPaused: paused, SpecPauseReason: reason, BindingStatus: st})
	}
	fmt.Fprintf(out, "Binding:   %s (object)\n", ref)
	writeStatusRows(out, &st)
	if paused && !st.Paused {
		// The operator has not seen the pause yet.
		fmt.Fprintf(out, "  Spec:    paused%s\n", reasonSuffix(reason))
	}
	return nil
}

// pause sets spec.paused and spec.pause_reason, or ends the pause.
func (f *objectFlag) pause(cmd *cobra.Command, newClient clusterClient, pause bool, why string) error {
	ref, api, err := f.api(newClient)
	if err != nil {
		return err
	}
	err = api.update(cmd.Context(), ref, func(spec map[string]any) error {
		if pause {
			spec["paused"] = true
			if why != "" {
				spec["pause_reason"] = why
			} else {
				delete(spec, "pause_reason")
			}
			return nil
		}
		spec["paused"] = false
		spec["pause_reason"] = ""
		spec["resume_request"] = requestTime()
		return nil
	})
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if pause {
		fmt.Fprintf(out, "Binding object %s paused\n", ref)
	} else {
		fmt.Fprintf(out, "Binding object %s resumed: the operator runs it on its next poll or push\n", ref)
	}
	return nil
}

// sync sets a new spec.sync_request, which has the operator run the binding.
// With pruneGuarded it sets a new spec.prune_guarded_request instead, which
// has the operator run a federation binding once with prune-guarded; a
// Binding without a federation source holds nothing, and is not written.
func (f *objectFlag) sync(cmd *cobra.Command, newClient clusterClient, pruneGuarded bool) error {
	ref, api, err := f.api(newClient)
	if err != nil {
		return err
	}
	err = api.update(cmd.Context(), ref, func(spec map[string]any) error {
		if !pruneGuarded {
			spec["sync_request"] = requestTime()
			return nil
		}
		if _, ok := spec["federation"]; !ok {
			return fmt.Errorf("--prune-guarded: the Binding object %s has no federation source: only the runs of a federation binding hold resources", ref)
		}
		spec["prune_guarded_request"] = requestTime()
		return nil
	})
	if err != nil {
		return err
	}
	if pruneGuarded {
		fmt.Fprintf(cmd.OutOrStdout(), "Binding object %s scheduled to make the changes it holds; its status shows the run\n", ref)
		return nil
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Binding object %s scheduled; its status shows the run\n", ref)
	return nil
}

// The wait of a destroy for the operator to take the pause of the spec, and
// the time between two reads of the object while it waits.
var (
	objectPauseWait = 30 * time.Second
	objectPausePoll = time.Second
)

// objectDestroy is what a destroy of a Binding object works from: one read
// of the object, with the binding, its status, its stacks and the releases
// they own as that read gives them.
type objectDestroy struct {
	obj    *bindingObject
	b      *config.GitOpsBinding
	st     gitops.BindingStatus
	stacks []string
	owned  []gitops.OwnedRelease
}

// errRunUnderWay is the refusal of a destroy while the binding runs.
var errRunUnderWay = errors.New("a run of the binding is under way")

// destroyOf reads what a destroy of the Binding object works from, and
// refuses what is not destroyed: an object with a federation source that is
// not the federation Binding, pruneGuarded for a Binding that is not, a
// Binding that has not run, one whose run is under way (the phase
// Applying), and a stack outside the namespace of an object that is no
// workbook Binding. The namespaces of the stacks are those the status
// names: the operator lets only a workbook Binding write outside its own
// namespace, so any other stack elsewhere is not one of its runs.
func (a objectAPI) destroyOf(ctx context.Context, ref objectRef, pruneGuarded bool) (*objectDestroy, error) {
	obj, err := a.get(ctx, ref)
	if err != nil {
		return nil, err
	}
	d := &objectDestroy{obj: obj}
	if d.b, err = obj.binding(ref); err != nil {
		return nil, err
	}
	if pruneGuarded && !d.b.IsFederation() {
		return nil, fmt.Errorf("--prune-guarded: the Binding object %s has no federation source: the destroy of its stacks holds nothing", ref)
	}
	if d.st, err = obj.bindingStatus(ref); err != nil {
		return nil, err
	}
	if d.stacks = gitops.StackNames(d.b, &d.st); len(d.stacks) == 0 {
		return nil, fmt.Errorf("the status of the Binding object %s names no stack: the binding has not run yet", ref)
	}
	if d.st.Phase == gitops.PhaseApplying {
		return nil, fmt.Errorf("%w (the status of the Binding object %s is %s): wait for its end", errRunUnderWay, ref, gitops.PhaseApplying)
	}
	if d.b.Tree == nil {
		for _, stack := range d.stacks {
			if ns, _, _ := strings.Cut(stack, "/"); ns != ref.namespace {
				return nil, fmt.Errorf("the status of the Binding object %s names the stack %s: only a workbook Binding has stacks outside its own namespace, "+
					"and this one is none, so the stack is not destroyed for it", ref, stack)
			}
		}
	}
	if d.owned, err = gitops.OwnedReleases(ctx, a.client, d.b, &d.st); err != nil {
		return nil, err
	}
	return d, nil
}

// list names the stacks and the releases of the destroy, each with its
// namespace.
func (d *objectDestroy) list(out io.Writer, ref objectRef) {
	fmt.Fprintf(out, "The Binding object %s has these stacks, which are destroyed:\n", ref)
	for _, stack := range d.stacks {
		fmt.Fprintf(out, "  - stack %s\n", stack)
	}
	if len(d.owned) == 0 {
		fmt.Fprintf(out, "The Binding object %s owns no release: nothing is uninstalled, and its status is written as that of a destroyed binding\n", ref)
		return
	}
	fmt.Fprintf(out, "They own these releases, which are uninstalled with their resources:\n")
	for _, o := range d.owned {
		fmt.Fprintf(out, "  - release %s/%s of the stack %s/%s (revision %d)\n", o.Namespace, o.Release, o.StackNamespace, o.Stack, o.Revision)
	}
}

// same reports whether the destroy is of the stacks and releases of other.
func (d *objectDestroy) same(other *objectDestroy) bool {
	return slices.Equal(d.stacks, other.stacks) && slices.Equal(d.owned, other.owned)
}

// names are the stacks and the releases of the destroy in one line.
func (d *objectDestroy) names() string {
	releases := make([]string, 0, len(d.owned))
	for _, o := range d.owned {
		releases = append(releases, fmt.Sprintf("%s/%s (revision %d)", o.Namespace, o.Release, o.Revision))
	}
	return fmt.Sprintf("stacks %s; releases %s", strings.Join(d.stacks, ", "), cmp.Or(strings.Join(releases, ", "), "none"))
}

// awaitPause reads the object until the operator took the pause of the spec
// (the status is paused with reason) and no run is under way, and returns
// what the destroy works from as that read gives it. The operator may have
// started a run before it saw the pause, and a destroy beside a run would
// leave what the run installs. After objectPauseWait it gives up: nothing
// is destroyed for an operator that does not answer.
func (a objectAPI) awaitPause(ctx context.Context, ref objectRef, reason string, pruneGuarded bool) (*objectDestroy, error) {
	deadline := time.Now().Add(objectPauseWait)
	for {
		d, err := a.destroyOf(ctx, ref, pruneGuarded)
		running := errors.Is(err, errRunUnderWay)
		switch {
		case err != nil && !running:
			return nil, err
		case err == nil && d.st.Paused && d.st.PauseReason == reason:
			return d, nil
		}
		if !time.Now().Before(deadline) {
			if running {
				return nil, err
			}
			return nil, fmt.Errorf("the operator did not take the pause of the Binding object %s within %s: its status does not say paused for this destroy "+
				"(does norca-gitops run, and lead?)", ref, objectPauseWait)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(objectPausePoll):
		}
	}
}

// destroy is gitops destroy of a Binding object: the releases of its stacks
// are uninstalled through the servers' stack destroy, with the client of
// the command (the token of the person who runs it, not a token of the
// Binding), and the object is paused. The stack of the federation Binding
// is destroyed as a federation destroy, which holds what stops work unless
// pruneGuarded; any other Binding holds nothing, and pruneGuarded is
// refused for it before anything is written.
//
// In this order, each step refusing before the next:
//
//  1. The object is read (destroyOf), and the write of its status is tried
//     as a dry run: that write comes last, after the destroy, and needs a
//     right of its own (write-status).
//  2. The stacks and releases are listed, and the person confirms.
//  3. The spec is paused: the operator follows the spec, and would install
//     the stack again otherwise.
//  4. The command waits until the operator took the pause and runs nothing
//     (awaitPause), and reads the object again: when its stacks or their
//     releases are not the ones listed, nothing is destroyed.
//  5. The stacks are destroyed; none when they own no release, as after a
//     destroy whose status write failed.
//  6. The status takes what a destroy leaves (BindingStatus.Destroyed: no
//     commit is the good one, so that the run after gitops resume --object
//     installs the stack again) and what the destroy held.
//
// From step 3 on the object stays paused whatever fails, and the errors
// say so.
func (f *objectFlag) destroy(cmd *cobra.Command, newClient clusterClient, yes, pruneGuarded bool) error {
	ref, api, err := f.api(newClient)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	listed, err := api.destroyOf(ctx, ref, pruneGuarded)
	if err != nil {
		return err
	}
	if err := api.putStatus(ctx, ref, listed.obj.status, 0, true); err != nil {
		if errors.Is(err, errObjectForbidden) {
			return fmt.Errorf("the token of the command may not write the status of the Binding object %s, which a destroy ends with "+
				"(the capability write-status of its kind, beside write): nothing was paused or destroyed: %w", ref, err)
		}
		return fmt.Errorf("the write of the status, which a destroy ends with, was refused in a dry run: nothing was paused or destroyed: %w", err)
	}
	out := cmd.OutOrStdout()
	listed.list(out, ref)
	if !yes && !confirmWith(cmd, "Destroy the stacks of the Binding object "+ref.String()+"?") {
		return errors.New("not destroyed")
	}

	var destroyed gitops.BindingStatus
	destroyed.Destroyed()
	reason := destroyed.PauseReason
	err = api.update(ctx, ref, func(spec map[string]any) error {
		spec["paused"], spec["pause_reason"] = true, reason
		return nil
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Binding object %s paused in its spec; waiting for the operator to take the pause\n", ref)
	stays := fmt.Sprintf("nothing was destroyed, and the Binding object %s stays paused (gitops resume --object %s ends the pause)", ref, ref)

	now, err := api.awaitPause(ctx, ref, reason, pruneGuarded)
	if err != nil {
		return fmt.Errorf("%w: %s; run the command again when the status of the object says paused", err, stays)
	}
	if !now.same(listed) {
		return fmt.Errorf("the stacks and releases of the Binding object %s are not the ones that were listed (now: %s): %s; "+
			"run the command again to see and confirm them", ref, now.names(), stays)
	}

	var held []string
	if len(now.owned) > 0 {
		runner := &gitops.Runner{
			Client: api.client, PruneGuarded: pruneGuarded,
			Report: func(e gitops.Event) { fmt.Fprintf(out, "[%s] %s\n", e.Phase, e.Details) },
		}
		held, err = gitops.DestroyStacks(ctx, runner, now.b, &now.st)
		writeDestroyHeld(out, "--object "+ref.String(), held)
		if err != nil {
			return fmt.Errorf("%w (the Binding object %s stays paused)", err, ref)
		}
	}
	err = api.updateStatus(ctx, ref, func(st *gitops.BindingStatus) {
		st.Destroyed()
		// What the destroy left is what the binding holds now.
		st.Held = held
	})
	if err != nil {
		return fmt.Errorf("the stacks are destroyed and the Binding object %s is paused, but its status was not written, so a resume would not "+
			"install them again: %w; run the command again: it writes the status", ref, err)
	}
	fmt.Fprintf(out, "Binding object %s destroyed and paused; gitops resume --object %s lets the operator install it again\n", ref, ref)
	return nil
}

// errObjectRollback is gitops rollback --object.
var errObjectRollback = usageError{errors.New("an operator binding is rolled back by a revert commit")}

// argsOrObject validates the arguments of a command that takes a binding
// name or, with --object, none.
func argsOrObject(f *objectFlag, named cobra.PositionalArgs) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if f.set() {
			return usageArgs(cobra.NoArgs)(cmd, args)
		}
		return usageArgs(named)(cmd, args)
	}
}
