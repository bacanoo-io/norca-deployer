// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The releases of a restored cluster are those of its backup, and the Rigger stack of a plan can be
// newer. So no apply puts the stack over them until somebody says it. Each directory can have a
// plan with a stack of the region, so the mark for that is in the cluster.

// stackMarkPath is the Variable of the mark. Nobody can give a binding the name _rigger, and the
// status of a binding has another last part.
const (
	stackMarkPath      = "gitops/_rigger/after-restore"
	stackMarkNamespace = "default"
	stackMarkItem      = "restore"
	stackMarkRight     = "to read the Variable " + stackMarkPath + " in the namespace " + stackMarkNamespace
)

// stackMark says that a restore ended and the stack of the plan waits.
type stackMark struct {
	Restore    string    `json:"restore"`
	Backup     string    `json:"backup"`
	BackupTime time.Time `json:"backup_time"`
	StartedAt  time.Time `json:"started_at"`

	index uint64
}

// stackMarkVar is the answer of the servers for the Variable.
type stackMarkVar struct {
	ModifyIndex uint64
	Items       map[string]string
}

func (v *stackMarkVar) mark() (*stackMark, error) {
	m := &stackMark{index: v.ModifyIndex}
	if err := json.Unmarshal([]byte(v.Items[stackMarkItem]), m); err != nil {
		return nil, err
	}
	return m, nil
}

// unreadableMark is the error of a mark that is damaged, or whose root key is lost. It does not go
// away by itself, and the flag --after-restore needs the mark too.
func unreadableMark(p *config.DeploymentPlan, err error) error {
	return fmt.Errorf("the Variable %s of the namespace %s, with which a restore holds the Rigger stack back, cannot be read: %w. "+
		"To go on, remove it with `norca var purge -region=%s -namespace=%s %s`. The next apply then puts the stack of its plan over the restored releases, "+
		"so look at `norca-deployer plan` before that",
		stackMarkPath, stackMarkNamespace, err, p.Metadata.Region, stackMarkNamespace, stackMarkPath)
}

// waits says why an apply leaves the stack out.
func (m *stackMark) waits() string {
	const format = "2006-01-02 15:04 MST"
	return fmt.Sprintf("the restore of %s brought the releases of the backup %s back, taken on %s, and the stack of the plan can be newer. "+
		"`norca-deployer plan` shows what it changes, and `norca-deployer apply --after-restore` applies it",
		m.StartedAt.UTC().Format(format), printable(m.Backup, ""), m.BackupTime.UTC().Format(format))
}

// Waiting says what an apply leaves out of every plan of a region, with the commands that end it: a
// workbook that is paused, and the Rigger stack after a restore. The plan does not matter, so it is for
// a cluster whose plan is not there yet. unknown is what nobody could read.
func Waiting(ctx context.Context, client gitops.APIClient, region string) (waits, unknown []string) {
	p := &config.DeploymentPlan{Metadata: config.MetadataConfig{Region: region}, Tree: &config.TreeStage{}}
	store := &gitops.VariableStore{Client: client}
	if st, err := store.Load(ctx, p.WorkbookBinding()); err != nil {
		unknown = append(unknown, fmt.Sprintf("nobody knows if the workbook is paused: %v", err))
	} else if st.Paused {
		waits = append(waits, "the workbook: "+pausedFor(st)+", and `norca-deployer gitops resume --workbook` ends the pause")
	}
	if m, err := heldStack(ctx, client, p); err != nil {
		unknown = append(unknown, err.Error())
	} else if m != nil {
		waits = append(waits, "the Rigger stack: "+m.waits())
	}
	return waits, unknown
}

func stackMarkQuery(p *config.DeploymentPlan) string {
	return url.Values{"namespace": {stackMarkNamespace}, "region": {p.Metadata.Region}}.Encode()
}

// changeStackMark writes or removes the mark. A 404 is fine for a mark that goes.
func changeStackMark(ctx context.Context, client gitops.APIClient, method, query string, body []byte) error {
	status, out, err := client.API(ctx, method, "/v1/var/"+stackMarkPath+"?"+query, body)
	if err == nil && (status == http.StatusOK || method == http.MethodDelete && (status == http.StatusNoContent || status == http.StatusNotFound)) {
		return nil
	}
	return fmt.Errorf("the Variable %s of the namespace %s, with which a restore holds the Rigger stack back: %w", stackMarkPath, stackMarkNamespace, apiError("the change", status, out, err))
}

// holdStack writes the mark of this restore, over the one of an earlier restore. The plan here
// needs no stack for it: another directory can have one.
func (s *restoreRun) holdStack(ctx context.Context, client gitops.APIClient) error {
	mark, err := json.Marshal(stackMark{Restore: s.st.ID, Backup: s.st.Backup, BackupTime: s.st.BackupTime, StartedAt: s.st.StartedAt})
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{"Namespace": stackMarkNamespace, "Path": stackMarkPath, "Items": map[string]string{stackMarkItem: string(mark)}})
	if err != nil {
		return err
	}
	return changeStackMark(ctx, client, http.MethodPut, stackMarkQuery(s.r.plan), body)
}

// heldStack is the mark in the cluster, nil without one. Without an answer nobody knows whether the
// stack may run, so it is an error.
func heldStack(ctx context.Context, client gitops.APIClient, p *config.DeploymentPlan) (*stackMark, error) {
	status, out, err := client.API(ctx, http.MethodGet, "/v1/var/"+stackMarkPath+"?"+stackMarkQuery(p), nil)
	fail := func(err error) error {
		return fmt.Errorf("nobody can tell whether the Rigger stack waits since a restore: %w", err)
	}
	switch {
	case err != nil:
		return nil, fail(err)
	case status == http.StatusNotFound:
		return nil, nil
	case status == http.StatusForbidden:
		return nil, fail(&rightError{stackMarkRight})
	case strings.Contains(out, gitops.NoSuchKey):
		return nil, unreadableMark(p, errors.New(printable(fmt.Sprintf("HTTP %d: %s", status, out), "")))
	case status != http.StatusOK:
		return nil, fail(errors.New("the Variable " + stackMarkPath + ": " + printable(fmt.Sprintf("HTTP %d: %s", status, out), "")))
	}
	var v stackMarkVar
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		return nil, fail(err)
	}
	m, err := v.mark()
	if err != nil {
		return nil, unreadableMark(p, err)
	}
	return m, nil
}

// releaseStack removes the mark after the stack was applied. The mark of a later restore stays.
func releaseStack(ctx context.Context, client gitops.APIClient, p *config.DeploymentPlan, m *stackMark) error {
	return changeStackMark(ctx, client, http.MethodDelete, stackMarkQuery(p)+"&cas="+strconv.FormatUint(m.index, 10), nil)
}
