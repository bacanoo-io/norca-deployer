// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// report says what the restored cluster has, and what waits for somebody. The restore did its work
// before, so a question without an answer is only a warning.
func (s *restoreRun) report() {
	s.reportNodes()
	s.reportClients()
	s.reportJobs()
	s.reportWaiting()
	line := func(what string, list []string) {
		if len(list) > 0 {
			s.r.printf("    %s:\n      %s\n", what, strings.Join(list, "\n      "))
		}
	}
	s.reportWarnings()
	s.reportLostKeys()
	line("These GitOps bindings are paused", s.st.Paused)
	if sec := s.r.plan.Secrets; sec != nil {
		var again []string
		for _, b := range sec.Bootstrap {
			if b.Overwrite {
				again = append(again, fmt.Sprintf("%s %s of the namespace %s", cmp.Or(b.Type, config.SecretTypeSecret), b.Path, cmp.Or(b.Namespace, "default")))
			}
		}
		line("The next apply writes the values of the plan over these, as they have overwrite", again)
	}
}

// reportWarnings repeats what the norca program said in step 7, many lines above.
func (s *restoreRun) reportWarnings() {
	s.warn(s.st.Warnings)
	if slices.ContainsFunc(s.st.Warnings, func(w string) bool { return strings.HasPrefix(w, notWhole[0]) }) && s.backup.HasKeyring {
		s.r.printf("      List the keys of the Consul KV, and restore each one, with the same options for the age identity:\n"+
			"        norca operator backup contents -type consul-kv %s\n        norca operator backup restore -consul-kv PATH:KEY %s\n", s.st.Backup, s.st.Backup)
	}
}

func (s *restoreRun) unknown(what string, err error) {
	s.r.printf("    [WARN] Nobody can tell %s: %v\n", what, err)
}

// few joins names, but not hundreds.
func few(names []string) string {
	const shown = 10
	if more := len(names) - shown; more > 0 {
		return strings.Join(names[:shown], ", ") + fmt.Sprintf(" and %d more", more)
	}
	return strings.Join(names, ", ")
}

func (s *restoreRun) reportNodes() {
	r := s.r
	nodes, err := nodeList("", func(query string, page any) error {
		_, err := s.get(nodesPath+"?"+query, false, page)
		return err
	})
	if err != nil {
		s.unknown("which clients are ready", err)
		return
	}
	var away, removed []string
	for i := range nodes {
		n := &nodes[i]
		if n.Status == "ready" {
			continue
		}
		away = append(away, printable(n.Name+" ("+n.Status+")", ""))
		if r.installed != nil && slices.ContainsFunc(r.installed.Removed, func(e state.RemovedNode) bool { return e.Name == n.Name }) {
			removed = append(removed, printable(n.Name, ""))
		}
	}
	r.printf("    Clients: %d of %d are ready\n", len(nodes)-len(away), len(nodes))
	if len(away) > 0 {
		r.printf("      not ready: %s\n", few(away))
	}
	if len(removed) > 0 {
		r.printf("      removed after the backup, so they do not come back: %s\n", few(removed))
	}
}

// reportClients names the clients of the plan that the restore did not bring back.
func (s *restoreRun) reportClients() {
	for _, l := range []struct {
		names []string
		what  string
	}{
		{s.leftOut, "Clients that gave no answer to the deployer, so an apply must prepare them"},
		{s.open, "Clients that were not back in time"},
		{s.byHand, "Clients that wait for a resync by hand (step 11 has the procedure)"},
	} {
		if len(l.names) > 0 {
			s.r.printf("    %s: %s\n", l.what, few(l.names))
		}
	}
}

func (s *restoreRun) reportJobs() {
	var jobs []struct{ Status string }
	if _, err := s.get("/v1/jobs?namespace=*", false, &jobs); err != nil {
		s.unknown("which jobs run", err)
		return
	}
	n := map[string]int{}
	for _, j := range jobs {
		n[j.Status]++
	}
	s.r.printf("    Jobs: %d, of which %d run, %d wait and %d are over\n", len(jobs), n["running"], n["pending"], n["dead"])
}

// reportWaiting names the deployments that wait for an approval again, and the operations that the
// backup caught in their work.
func (s *restoreRun) reportWaiting() {
	var deployments []struct {
		ID, Namespace, JobID, Status string
		Gate                         *struct{ Decision string }
	}
	if _, err := s.get("/v1/deployments?namespace=*", false, &deployments); err != nil {
		s.unknown("which deployments wait for an approval", err)
	}
	for _, d := range deployments {
		if d.Status == "pending" && d.Gate != nil && d.Gate.Decision == "" {
			s.r.printf("    The deployment %s of the job %s waits for an approval\n", printable(d.ID, ""), printable(d.Namespace+"/"+d.JobID, ""))
		}
	}

	var operations []struct {
		Namespace, Name string
		ModifyIndex     uint64
		Spec            struct{ Stack string }
		Status          struct{ Phase string }
	}
	status, err := s.get("/v1/objects/rigger.norca.io/Operation?namespace=*", false, &operations)
	if err != nil && status != http.StatusNotFound {
		s.unknown("which operations the backup interrupted", err)
	}
	for _, o := range operations {
		// An older one was interrupted before the backup.
		if o.Status.Phase == "Interrupted" && o.ModifyIndex > s.st.BackupIndex {
			s.r.printf("    [WARN] The operation %s of the stack %s ran during the backup and does not go on. Its releases can be half applied: apply the stack again\n",
				printable(o.Name, ""), printable(o.Namespace+"/"+o.Spec.Stack, ""))
		}
	}
}

// goesOn are the commands after a restore.
func (s *restoreRun) goesOn() string {
	p := s.r.plan
	text := "Look at the cluster now, and then at what an apply changes:\n  norca-deployer status\n  norca-deployer plan\n  norca-deployer apply\n"
	if p.Rigger != nil && p.Rigger.HasStack() {
		text += "An apply leaves the Rigger stack of the plan out until you say that it may put its state over the restored one:\n  norca-deployer apply --after-restore\n"
	}
	if b := p.WorkbookBinding(); b != nil && b.Region == s.st.Region {
		text += "The workbook of the plan is paused. An apply runs it again after:\n  norca-deployer gitops resume --workbook\n"
	}
	if len(s.st.Paused) > 0 {
		text += "A paused binding runs again after:\n  norca-deployer gitops resume <binding>\n  norca-deployer gitops resume --object <namespace>/<name>\n"
	}
	if p.Security.TLSEnabled && len(p.CACopies()) > 0 {
		text += "Machines of security.pki.ca_copies can have another CA than the servers now. The first command shows it, and the second one gives them the right one:\n" +
			"  norca-deployer pki send-ca --show\n  norca-deployer pki send-ca\n"
	}
	return text
}
