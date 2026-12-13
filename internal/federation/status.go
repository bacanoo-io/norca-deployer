// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package federation

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
)

// Status prints the state of the federation as the region of a holds it:
// the region and whether it is the origin or a mirror, the origin, the
// regions (sorted), the lineage of its copy of the config ("none" while it
// holds none), the pointer (digest and object) or "none", the pair the
// next publish takes, the configuration binding of the region (its phase,
// the revision it applied last, its last error, a "Waiting:" line while its
// runs wait for a package the region does not hold yet, an "Older:" line
// when it only planned the package of the pointer because that one is older
// than the applied one, a "Request:" line for a request that ended without
// what it asked for, a "Planned:" line with the object of the package the
// held resources are of, and one "Held:" line for each resource it holds; "not
// written yet" without a Binding object), and
// one "warning:" line for each warning of the server.
//
// A Binding that cannot be read is no error of Status: its one "Binding:"
// line says why (the token may not read gitops.norca.io/Binding objects in
// norca-system, or the error), and the state of the federation is printed
// as always.
func Status(ctx context.Context, a FederationAPI, w io.Writer) error {
	cur, _, err := a.Current((&api.QueryOptions{}).WithContext(ctx))
	if err != nil {
		return fmt.Errorf("reading the state of the federation: %w", err)
	}

	binding, bindingErr := a.Binding(ctx)

	var b strings.Builder

	role := "origin"
	if cur.Mirror {
		role = "mirror"
	}

	fmt.Fprintf(&b, "Region:  %s (%s)\n", cur.Region, role)
	fmt.Fprintf(&b, "Origin:  %s\n", cur.Origin)
	fmt.Fprintf(&b, "Regions: %s\n", strings.Join(slices.Sorted(slices.Values(cur.Regions)), ", "))

	lineage := cur.Lineage
	if lineage == "" {
		lineage = "none"
	}

	fmt.Fprintf(&b, "Lineage: %s\n", lineage)

	if p := cur.Pointer; p != nil {
		fmt.Fprintf(&b, "Pointer: %d.%d\n  digest %s\n  object %s\n", p.Epoch, p.Version, p.Digest, p.Object)
	} else {
		b.WriteString("Pointer: none\n")
	}

	if cur.Next == (api.FederationPair{}) {
		b.WriteString("Next:    none\n")
	} else {
		fmt.Fprintf(&b, "Next:    %d.%d\n", cur.Next.Epoch, cur.Next.Version)
	}

	writeBinding(&b, binding, bindingErr)

	for _, warning := range cur.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", warning)
	}

	_, err = io.WriteString(w, b.String())

	return err
}

// writeBinding writes the lines of the configuration binding of Status: v
// as read, or the one line of err when it could not be read.
func writeBinding(b *strings.Builder, v *BindingView, err error) {
	switch {
	case errors.Is(err, ErrBindingForbidden):
		fmt.Fprintf(b, "Binding: %s (the Binding %s/%s)\n", ErrBindingForbidden, bindingNamespace, bindingName)

		return
	case err != nil:
		fmt.Fprintf(b, "Binding: cannot be read: %s\n", strings.Join(strings.Fields(err.Error()), " "))

		return
	case v == nil:
		b.WriteString("Binding: not written yet\n")

		return
	case v.Phase == "":
		b.WriteString("Binding: no status yet (norca-gitops has not run it)\n")
	default:
		fmt.Fprintf(b, "Binding: %s\n", v.Phase)
	}

	applied := v.LastAppliedCommit
	if applied == "" {
		applied = "none"
	}

	fmt.Fprintf(b, "Applied: %s\n", applied)

	if v.LastError != "" {
		fmt.Fprintf(b, "Error:   %s\n", v.LastError)
	}

	if v.Waits > 0 {
		since := ""
		if !v.WaitSince.IsZero() {
			since = " since " + v.WaitSince.UTC().Format(time.RFC3339)
		}

		// The words of the operator's Ready message and of gitops status.
		runs := "runs"
		if v.Waits == 1 {
			runs = "run"
		}

		fmt.Fprintf(b, "Waiting: %d %s waited for the package%s\n", v.Waits, runs, since)
	}

	if v.Older != "" {
		fmt.Fprintf(b, "Older:   %s\n", v.Older)
	}

	if v.RequestEnded != "" {
		fmt.Fprintf(b, "Request: %s\n", v.RequestEnded)
	}

	// What is held is of this package: a prune-guarded request is for it.
	if v.PlannedObject != "" && len(v.Held) > 0 {
		fmt.Fprintf(b, "Planned: %s\n", v.PlannedObject)
	}

	for _, held := range v.Held {
		fmt.Fprintf(b, "Held:    %s\n", held)
	}
}

// History prints the published versions as the API returns them, newest
// first, one line each: the pair, the time (UTC, RFC 3339), the signers and
// the message when there is one.
func History(ctx context.Context, a FederationAPI, w io.Writer) error {
	items, _, err := a.History((&api.QueryOptions{}).WithContext(ctx))
	if err != nil {
		return fmt.Errorf("reading the history of the federation: %w", err)
	}

	if len(items) == 0 {
		_, err = io.WriteString(w, "no versions published\n")

		return err
	}

	var b strings.Builder

	for _, it := range items {
		fmt.Fprintf(&b, "%d.%d  %s  %s", it.Pair.Epoch, it.Pair.Version, it.Time.UTC().Format(time.RFC3339), it.Signer)

		if it.Message != "" {
			b.WriteString("  " + it.Message)
		}

		b.WriteByte('\n')
	}

	_, err = io.WriteString(w, b.String())

	return err
}
