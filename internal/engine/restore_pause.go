// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// bindingKind is the kind of the bindings of the operator norca-gitops.
const bindingKind = "gitops.norca.io/Binding"

// pause stops everything that would put the state of Git over the restored one. The backup is
// older than Git, so somebody looks first.
func (s *restoreRun) pause(context.Context) error {
	r, reason := s.r, "restored from backup "+s.st.Backup
	// An interrupt does not cut a request, and the next step asks for it.
	ctx := r.abortCtx()
	if err := s.newRootKey(); err != nil {
		return err
	}
	store := &gitops.VariableStore{Client: remoteAPI{cli: s.first.cli(r, s.token)}}
	bindings, err := store.List(ctx)
	if err != nil {
		return err
	}
	// Those of the plan can be younger than the backup, so that it has no status of them.
	for _, b := range r.plan.AllGitOpsBindings() {
		same := func(o config.GitOpsBinding) bool {
			return o.Name == b.Name && cmp.Or(o.Namespace, "default") == cmp.Or(b.Namespace, "default")
		}
		if cmp.Or(b.Region, s.st.Region) == s.st.Region && !slices.ContainsFunc(bindings, same) {
			bindings = append(bindings, b)
		}
	}
	// Another directory can have a plan with a workbook, so the pause of it is always written, as the
	// mark for the Rigger stack.
	workbook := config.GitOpsBinding{Name: config.WorkbookStatus, Region: s.st.Region}
	if err := gitops.PauseAll(ctx, store, append(slices.Clone(bindings), workbook), reason, s.backup.lacksKeys()); err != nil {
		return s.refusedWrite(err)
	}
	var paused []string
	for _, b := range bindings {
		paused = append(paused, fmt.Sprintf("%s of the namespace %s", b.Name, cmp.Or(b.Namespace, "default")))
	}
	objects, err := s.pauseObjects(reason)
	if err != nil {
		return err
	}
	if err := s.holdStack(ctx, store.Client); err != nil {
		return s.refusedWrite(err)
	}
	s.st.Paused = append(paused, objects...)
	r.printf("    [OK] %d bindings are paused, and no apply puts a workbook or a Rigger stack over the restored releases\n", len(s.st.Paused))
	return nil
}

// refusedWrite is the error of a Variable that the servers did not write, with the way on when their
// admission refused it. No client runs a job yet, so a webhook that is a job cannot answer.
func (s *restoreRun) refusedWrite(err error) error {
	if !strings.Contains(err.Error(), "admission webhook") && !strings.Contains(err.Error(), "denied by admission control") {
		return err
	}
	return fmt.Errorf("%w\nThe other servers were not started. Without this Variable, an apply could put a newer state over the restored one.\n"+
		"  - If a webhook refuses it or gives no answer (no client runs a job yet), take the webhook out of admission.webhooks in the plan, and run the restore again. "+
		"After the restore, put it back and apply.\n"+
		"  - If an admission policy of the backup refuses it, delete this policy, and run the restore again. After the restore, write the policy again:\n%s",
		err, s.norcaByHand("admission-policy delete", "NAME"))
}

// pauseObjects pauses the Binding objects of the operator, and names them with their owners.
func (s *restoreRun) pauseObjects(reason string) ([]string, error) {
	var list []nodeGroup
	status, err := s.get("/v1/objects/"+bindingKind+"?namespace=*", false, &list)
	if status == http.StatusNotFound {
		return nil, nil // the cluster does not know the kind
	}
	if err != nil {
		return nil, fmt.Errorf("the Binding objects: %w", err)
	}
	if len(list) == 0 {
		return nil, nil
	}
	owners, err := objectOwners(s.r.machineQuery(s.r.abortCtx(), []*target{s.first}, s.token), bindingKind)
	if err != nil {
		return nil, fmt.Errorf("the owners of the Binding objects: %w", err)
	}
	var paused []string
	for _, o := range list {
		namespace, _ := o["Namespace"].(string)
		name := namespace + "/" + o.name()
		if err := s.pauseObject(namespace, o.name(), reason); err != nil {
			return nil, fmt.Errorf("the Binding object %s is not paused, and it could put a newer state over the restored one (the other servers were not started): %w. "+
				"If the job of a webhook does not run yet, take the webhook out of the kind %s until the restore is over", name, err, bindingKind)
		}
		line := "the object " + name
		if owner := owners[name]; owner != "" {
			line += ", which belongs to " + owner + ": its next run ends the pause"
		}
		paused = append(paused, printable(line, ""))
	}
	return paused, nil
}

func (s *restoreRun) pauseObject(namespace, name, reason string) error {
	path := "/v1/object/" + bindingKind + "/" + url.PathEscape(name) + "?namespace=" + url.QueryEscape(namespace)
	for try := 1; ; try++ {
		var o nodeGroup // it keeps the numbers of any object
		if _, err := s.get(path, false, &o); err != nil {
			return err
		}
		spec := o.spec()
		if spec == nil {
			return errors.New("it has no spec")
		}
		if spec["paused"] == true {
			return nil // with the reason of somebody else, or that of an earlier run
		}
		spec["paused"], spec["pause_reason"] = true, reason
		body, err := json.Marshal(o)
		if err != nil {
			return err
		}
		status, out, err := s.first.cli(s.r, s.token).api(writes, http.MethodPut, path+"&cas="+strconv.FormatInt(wholeNumber(o["ModifyIndex"]), 10), body)
		switch {
		case err == nil && status == http.StatusConflict && try < groupTries:
			continue
		case err != nil || status != http.StatusOK:
			return apiError("the change", status, out, err)
		}
		return nil
	}
}
