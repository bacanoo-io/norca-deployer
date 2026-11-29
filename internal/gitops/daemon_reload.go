// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"errors"
	"fmt"
	"slices"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Reload is what a reload of the configuration replaces in a running
// daemon (tree watch on SIGHUP): the bindings (their secrets resolved),
// the notifications, and the client of the cluster with the status store.
type Reload struct {
	Bindings      []config.GitOpsBinding
	Notifications []config.GitOpsNotification
	Client        APIClient
	Store         StatusStore
}

// Reload replaces the bindings, notifications and client of the daemon.
// The bindings must keep their names; a run under way ends with what it
// started with. It returns what only a restart changes (the poll and drift
// intervals, whose timers run).
func (d *Daemon) Reload(r Reload) ([]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !slices.Equal(bindingNames(d.bindings), bindingNames(r.Bindings)) {
		return nil, errors.New("the names of the bindings changed: restart the daemon")
	}
	var restart []string
	for i, b := range r.Bindings {
		old := d.bindings[i]
		if b.PollInterval() != old.PollInterval() {
			restart = append(restart, fmt.Sprintf("binding %s: poll_interval", b.Name))
		}
		if b.DriftInterval() != old.DriftInterval() {
			restart = append(restart, fmt.Sprintf("binding %s: drift_interval", b.Name))
		}
	}
	if r.Client != nil {
		d.reconciler.SetClient(r.Client)
	}
	if r.Store != nil {
		d.reconciler.SetStore(r.Store)
	}
	for _, b := range r.Bindings {
		d.reconciler.RegisterBinding(b)
	}
	d.bindings = r.Bindings
	d.notifier.SetTargets(r.Notifications)
	return restart, nil
}

// Bindings returns the bindings of the daemon.
func (d *Daemon) Bindings() []config.GitOpsBinding {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return slices.Clone(d.bindings)
}

func bindingNames(bs []config.GitOpsBinding) []string {
	names := make([]string, 0, len(bs))
	for _, b := range bs {
		names = append(names, b.Name)
	}
	return names
}
