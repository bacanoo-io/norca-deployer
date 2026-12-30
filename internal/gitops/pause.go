// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// List are the bindings whose status is in the cluster, in all namespaces: also those of other
// plans. A binding of it has its name and its namespace only. A name that begins with _ belongs to
// the deployer: the workbook of a plan (config.WorkbookStatus) is no binding.
func (v *VariableStore) List(ctx context.Context) ([]config.GitOpsBinding, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	query := url.Values{"namespace": {"*"}, "prefix": {"gitops/"}}
	status, body, err := v.Client.API(ctx, http.MethodGet, "/v1/vars?"+query.Encode(), nil)
	if err == nil && status != http.StatusOK {
		err = &apiError{Status: status, Body: body}
	}
	var found []struct{ Namespace, Path string }
	if err == nil {
		err = json.Unmarshal([]byte(body), &found)
	}
	if err != nil {
		return nil, fmt.Errorf("the list of the bindings: %w", err)
	}

	var res []config.GitOpsBinding
	for _, f := range found {
		parts := strings.Split(f.Path, "/")
		if len(parts) == 3 && parts[1] != "" && !strings.HasPrefix(parts[1], "_") && f.Path == statusPath(parts[1]) {
			res = append(res, config.GitOpsBinding{Name: parts[1], Namespace: f.Namespace})
		}
	}
	return res, nil
}

// NoSuchKey is in the answer of a server that cannot read a Variable because its root key is lost.
const NoSuchKey = "no such key"

// keyLost says whether the root key of a Variable is lost. Any other error can end by itself, and
// the status is still there.
func keyLost(err error) bool {
	return StatusOf(err) >= http.StatusInternalServerError && strings.Contains(err.Error(), NoSuchKey)
}

// PauseAll pauses each binding until gitops resume. One that only gitops resume runs again
// already keeps its reason. If unreadable is true, the servers lost the key of the Variables: a
// status that they cannot read is replaced by an empty one with the pause.
func PauseAll(ctx context.Context, store *VariableStore, bindings []config.GitOpsBinding, reason string, unreadable bool) error {
	for i := range bindings {
		b := &bindings[i]
		_, err := UpdateStatus(ctx, store, b, func(st *BindingStatus) {
			if !st.hardPaused() {
				st.Pause(reason)
			}
		})
		if unreadable && keyLost(err) {
			st := &BindingStatus{Binding: b.Name, Updated: time.Now()}
			st.Pause(reason)
			if resetErr := store.reset(ctx, b, st); resetErr != nil {
				err = errors.Join(err, resetErr)
			} else {
				err = nil
			}
		}
		if err != nil {
			return fmt.Errorf("the binding %s of the namespace %s is not paused: %w", b.Name, namespaceOf(b), err)
		}
	}
	return nil
}
