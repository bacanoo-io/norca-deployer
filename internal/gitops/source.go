// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// SourceVersion is the version of a published stack a constraint resolves
// to, and the address the servers fetch it from.
type SourceVersion struct {
	Address string
	Version string
}

// stackDetail is the part of GET /v1/rigger/registry/<name>/stack a
// binding needs.
type stackDetail struct {
	Source   string
	Metadata *struct {
		Version string `json:"version"`
	}
}

// ResolveSource asks the servers which version of the published stack of a
// binding a constraint names (the binding's version when constraint is
// empty): the newest that meets it in the registry as it was last synced.
// The servers fetch that version and check its signatures to answer.
func ResolveSource(ctx context.Context, client APIClient, b *config.GitOpsBinding, constraint string) (*SourceVersion, error) {
	if constraint == "" {
		constraint = b.Version
	}

	q := url.Values{"name": {b.Source}}
	if constraint != "" {
		q.Set("version", constraint)
	}
	if b.Namespace != "" {
		q.Set("namespace", b.Namespace)
	}
	if b.Region != "" {
		q.Set("region", b.Region)
	}

	var detail stackDetail
	if err := getAPI(ctx, client, "/v1/rigger/registry/"+url.PathEscape(b.RegistryName())+"/stack?"+q.Encode(), &detail); err != nil {
		return nil, fmt.Errorf("resolving the stack %s of the registry %s: %w", b.Source, b.RegistryName(), err)
	}

	if detail.Metadata == nil || detail.Metadata.Version == "" {
		return nil, fmt.Errorf("resolving the stack %s of the registry %s: %w", b.Source, b.RegistryName(), errors.New("the servers named no version"))
	}

	address := detail.Source
	if address == "" {
		address = b.Source
	}

	return &SourceVersion{Address: address, Version: detail.Metadata.Version}, nil
}

// sourceHead is what a poll of a binding of a published stack sees: the
// version its constraint resolves to, after a sync of its registry when
// sync_registries names it (the servers sync no registry by themselves).
func (r *Reconciler) sourceHead(ctx context.Context, client APIClient, b *config.GitOpsBinding) (string, error) {
	if slices.Contains(b.SyncRegistries, b.RegistryName()) {
		if err := SyncRegistry(ctx, client, b.RegistryName(), b.Region); err != nil {
			return "", err
		}
	}

	v, err := ResolveSource(ctx, client, b, "")
	if err != nil {
		return "", err
	}

	return v.Version, nil
}

// runSource is a run of a binding of a published stack: the registries are
// synced, the version resolved (pinned, the one the poll saw or a
// rollback names, when opts has a commit), and the servers plan and apply
// that version. Nothing is fetched here: the servers fetch the stack and
// check its signatures.
func (r *Runner) runSource(ctx context.Context, b *config.GitOpsBinding, opts *FetchOptions, values map[string]any) (*Result, error) {
	if err := r.syncRegistries(ctx, b); err != nil {
		return nil, fmt.Errorf("gitops binding %s: %w", b.Name, err)
	}

	v, err := ResolveSource(ctx, r.Client, b, opts.CommitSHA)
	if err != nil {
		return nil, fmt.Errorf("gitops binding %s: %w", b.Name, err)
	}

	r.report(Event{Phase: PhaseFetch, Commit: v.Version,
		Details: fmt.Sprintf("the stack %s of the registry %s is at version %s", b.Source, b.RegistryName(), v.Version)})

	return r.syncAndTest(ctx, b, &StackRun{
		Binding:   b.Name,
		Sensitive: b.SecretValues,
		Namespace: b.Namespace,
		Region:    b.Region,
		Source:    v.Address,
		Version:   v.Version,
		Values:    values,
		Adopt:     r.Adopt,
		Prune:     b.Prune(),
		PlanOnly:  b.PlanOnly(),
		Commit:    v.Version,
	})
}

// BindingSource is where a binding takes its stack from, for a listing:
// the package of the federation, the published stack and its constraint, or
// the repository URL without its credentials.
func BindingSource(b *config.GitOpsBinding) string {
	if b.IsFederation() {
		return fmt.Sprintf("the federation package (%d trusted keys)", len(b.Federation.TrustedKeys))
	}

	if !b.IsSource() {
		return SanitizeURL(b.EffectiveRepo().URL)
	}

	text := b.Source
	if b.Version != "" {
		text += " " + b.Version
	}

	return text + " (registry " + b.RegistryName() + ")"
}
