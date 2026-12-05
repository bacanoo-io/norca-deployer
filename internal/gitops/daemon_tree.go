// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"
)

// The states of the watcher of a tree (platform-management-design.md §11a).
const (
	WatchIdle     = "idle"
	WatchRunning  = "running"
	WatchPaused   = "paused"
	WatchDegraded = "degraded"
	// WatchFrozen: the commit has a freeze file; WatchWaiting: a commit
	// waits for the change window.
	WatchFrozen  = "frozen"
	WatchWaiting = "waiting"
	// WatchAwaitingApproval: the deployments of the last apply wait for an
	// operator's approval.
	WatchAwaitingApproval = "awaiting-approval"
)

// TreeWatchStatus is the answer of GET /v1/workbook/status.
type TreeWatchStatus struct {
	Binding string `json:"binding"`
	// State is idle, running, paused, degraded, frozen, waiting or
	// awaiting-approval.
	State  string         `json:"state"`
	Source string         `json:"source"`
	Mode   string         `json:"mode"`
	Status *BindingStatus `json:"status,omitempty"`
	// StatusError is why the binding status was not read.
	StatusError string `json:"status_error,omitempty"`
}

// TreeDrift is the answer of GET /v1/workbook/drift.
type TreeDrift struct {
	Binding        string           `json:"binding"`
	LastDriftCheck time.Time        `json:"last_drift_check,omitzero"`
	Drifted        []DriftedRelease `json:"drifted"`
}

// routeTree adds the API of tree watch (design §11a) for its one binding,
// next to the routes of the GitOps daemon.
func (d *Daemon) routeTree(mux *http.ServeMux) {
	mux.HandleFunc("/v1/workbook/webhook", d.handleWebhook)
	mux.HandleFunc("/v1/workbook/status", d.protected(d.handleTreeStatus))
	mux.HandleFunc("/v1/workbook/logs", d.protected(d.handleTreeLogs(false)))
	mux.HandleFunc("/v1/workbook/runs", d.protected(d.handleTreeLogs(true)))
	mux.HandleFunc("/v1/workbook/drift", d.protected(d.handleTreeDrift))
	mux.HandleFunc("/v1/workbook/graph", d.protected(d.handleTreeGraph))
	mux.HandleFunc("/v1/workbook/sync", d.protected(d.handleTreeSync))
	mux.HandleFunc("/v1/workbook/pause", d.protected(d.handleTreePause(true)))
	mux.HandleFunc("/v1/workbook/resume", d.protected(d.handleTreePause(false)))
}

// handleHealth is the liveness of the daemon, for a service check or a
// systemd watchdog. It tells nothing about the bindings, so it needs no
// token.
func (d *Daemon) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// treeBinding is the name of the one binding of tree watch.
func (d *Daemon) treeBinding() string {
	bindings := d.Bindings()
	if len(bindings) == 0 {
		return ""
	}
	return bindings[0].Name
}

func (d *Daemon) handleTreeStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	bindings := d.Bindings()
	if len(bindings) == 0 {
		http.Error(w, "no workbook binding", http.StatusNotFound)
		return
	}
	b := bindings[0]
	res := TreeWatchStatus{Binding: b.Name, State: WatchIdle, Source: BindingSource(&b), Mode: b.Mode()}
	st, err := d.reconciler.Status(r.Context(), b.Name)
	if err != nil {
		res.StatusError = err.Error()
	} else {
		res.Status = st
	}
	res.State = watchState(st, d.reconciler.Running(b.Name))
	writeJSON(w, http.StatusOK, res)
}

// watchState is the state of the watcher from the binding status and
// whether a run is in progress.
func watchState(st *BindingStatus, running bool) string {
	switch {
	case running:
		return WatchRunning
	case st == nil:
		return WatchIdle
	case st.Paused:
		return WatchPaused
	case st.Phase == PhaseDegraded:
		return WatchDegraded
	case st.Phase == PhaseAwaitingApproval:
		return WatchAwaitingApproval
	case st.Frozen != "":
		return WatchFrozen
	case !st.WindowWait.IsZero():
		return WatchWaiting
	}
	return WatchIdle
}

// handleTreeLogs answers the log of the binding (?tail=N, default 50);
// with runs only the outcomes of the runs.
func (d *Daemon) handleTreeLogs(runs bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		n := 50
		if parsed, err := strconv.Atoi(r.URL.Query().Get("tail")); err == nil && parsed > 0 {
			n = parsed
		}
		if !runs {
			writeJSON(w, http.StatusOK, d.logger.Tail(n, d.treeBinding()))
			return
		}
		entries := []LogEntry{}
		for _, e := range d.logger.Tail(0, d.treeBinding()) {
			if e.Phase == "SUCCESS" || e.Phase == "FAILED" || e.Phase == "SKIPPED" {
				entries = append(entries, e)
			}
		}
		if len(entries) > n {
			entries = entries[len(entries)-n:]
		}
		writeJSON(w, http.StatusOK, entries)
	}
}

func (d *Daemon) handleTreeDrift(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := d.treeBinding()
	st, err := d.reconciler.Status(r.Context(), name)
	if err != nil {
		http.Error(w, "the binding status was not read: "+err.Error(), http.StatusBadGateway)
		return
	}
	res := TreeDrift{Binding: name, LastDriftCheck: st.LastDriftCheck, Drifted: st.Drifted}
	if res.Drifted == nil {
		res.Drifted = []DriftedRelease{}
	}
	writeJSON(w, http.StatusOK, res)
}

// TreeGrapher renders the graph of the tree of a binding's last run: the
// tree applier of this program does.
type TreeGrapher interface {
	RenderGraph(binding, format string) (commit string, out []byte, ok bool, err error)
}

// handleTreeGraph answers the order of the stacks and the dependencies of
// their releases of the tree of the last run (?format=text, dot, mermaid
// or json; the commit in the header X-Norca-Workbook-Commit).
func (d *Daemon) handleTreeGraph(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	g, ok := d.tree.(TreeGrapher)
	if !ok {
		http.Error(w, "no workbook applier", http.StatusNotFound)
		return
	}
	format := r.URL.Query().Get("format")
	if format == "" {
		format = "text"
	}
	commit, out, built, err := g.RenderGraph(d.treeBinding(), format)
	switch {
	case !built:
		http.Error(w, "no run has built the workbook yet", http.StatusNotFound)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("X-Norca-Workbook-Commit", commit)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if format == "json" {
		w.Header().Set("Content-Type", "application/json")
	} else {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	_, _ = w.Write(out) //nolint:gosec // G705: plain text or JSON with nosniff, never HTML
}

// handleTreeSync starts a run now, as gitops sync does.
func (d *Daemon) handleTreeSync(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := d.treeBinding()
	if name == "" {
		http.Error(w, "no workbook binding", http.StatusNotFound)
		return
	}
	d.reconciler.ScheduleTrigger(name, TriggerManual, nil)
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "scheduled", "binding": name})
}

// handleTreePause pauses (?reason=) or resumes the binding in its status.
func (d *Daemon) handleTreePause(pause bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost && r.Method != http.MethodPut {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		st, err := d.reconciler.SetPaused(r.Context(), d.treeBinding(), pause, r.URL.Query().Get("reason"))
		if err != nil {
			http.Error(w, "the binding status was not changed: "+err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, http.StatusOK, st)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
