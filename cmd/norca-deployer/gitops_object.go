// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"reflect"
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
// whether it has a federation source, whose stack is destroyed as a
// federation destroy. The repository, the keys and the policy of the spec
// are not read: this CLI does not carry the operator, and runs no Binding.
func (o *bindingObject) binding(ref objectRef) *config.GitOpsBinding {
	b := &config.GitOpsBinding{Name: ref.namespace + "." + ref.name}
	b.Region, _ = o.spec["region"].(string)
	if o.spec["workbook"] != nil {
		b.Tree = &config.GitOpsTree{}
	} else {
		b.Namespace = ref.namespace
	}
	if o.spec["federation"] != nil {
		b.Federation = &config.GitOpsFederation{}
	}
	return b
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
		err = a.putStatus(ctx, ref, status, obj.modifyIndex)
		if !errors.Is(err, errObjectConflict) {
			return err
		}
		if attempt > 0 {
			return fmt.Errorf("%w (twice in a row): run the command again", err)
		}
	}
}

// putStatus replaces the status of the object, if its ModifyIndex is still
// cas.
func (a objectAPI) putStatus(ctx context.Context, ref objectRef, status map[string]any, cas uint64) error {
	body, err := json.Marshal(map[string]any{"Status": status})
	if err != nil {
		return err
	}
	q := url.Values{"namespace": {ref.namespace}, "cas": {strconv.FormatUint(cas, 10)}}
	code, answer, err := a.client.API(ctx, http.MethodPut, ref.path()+"/status?"+q.Encode(), body)
	if err != nil {
		return err
	}
	switch code {
	case http.StatusOK:
		return nil
	case http.StatusConflict:
		return errObjectConflict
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

// destroy is gitops destroy of a Binding object: the releases of its stacks
// are uninstalled through the servers' stack destroy, with the client of
// the command (the token of the person who runs it, not a token of the
// Binding), and the object is paused. The stack of a Binding with a
// federation source is destroyed as a federation destroy, which holds what
// stops work unless pruneGuarded; a Binding without one holds nothing, and
// pruneGuarded is refused for it before anything is written.
//
// The operator follows the spec, so the pause is written there, and before
// the destroy: the operator would install the stack again otherwise. It
// stays when the destroy fails. The status then takes what a destroy leaves
// (BindingStatus.Destroyed: no commit is the good one, so that the run
// after gitops resume --object installs the stack again) and what the
// destroy held.
func (f *objectFlag) destroy(cmd *cobra.Command, newClient clusterClient, yes, pruneGuarded bool) error {
	ref, api, err := f.api(newClient)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	obj, err := api.get(ctx, ref)
	if err != nil {
		return err
	}
	b := obj.binding(ref)
	if pruneGuarded && !b.IsFederation() {
		return fmt.Errorf("--prune-guarded: the Binding object %s has no federation source: the destroy of its stacks holds nothing", ref)
	}
	st, err := obj.bindingStatus(ref)
	if err != nil {
		return err
	}
	if st.Stack == "" && len(st.Stacks) == 0 {
		return fmt.Errorf("the status of the Binding object %s names no stack: the binding has not run yet", ref)
	}
	owned, err := gitops.OwnedReleases(ctx, api.client, b, &st)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "The Binding object %s owns these releases, which are uninstalled with their resources:\n", ref)
	for _, o := range owned {
		fmt.Fprintf(out, "  - release %s/%s of the stack %s (revision %d)\n", o.Namespace, o.Release, o.Stack, o.Revision)
	}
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
	fmt.Fprintf(out, "Binding object %s paused: the operator does not run it again until gitops resume --object %s\n", ref, ref)

	runner := &gitops.Runner{
		Client: api.client, PruneGuarded: pruneGuarded,
		Report: func(e gitops.Event) { fmt.Fprintf(out, "[%s] %s\n", e.Phase, e.Details) },
	}
	held, err := gitops.DestroyStacks(ctx, runner, b, &st)
	writeDestroyHeld(out, "--object "+ref.String(), held)
	if err != nil {
		return fmt.Errorf("%w (the Binding object %s stays paused)", err, ref)
	}
	err = api.updateStatus(ctx, ref, func(st *gitops.BindingStatus) {
		st.Destroyed()
		// What the destroy left is what the binding holds now.
		st.Held = held
	})
	if err != nil {
		return err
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
