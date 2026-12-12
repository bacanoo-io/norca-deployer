// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package federation

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
)

// Status prints the state of the federation as the region of a holds it:
// the region and whether it is the origin or a mirror, the origin, the
// regions (sorted), the pointer (digest and object) or "none", the pair the
// next publish takes, and one "warning:" line for each warning of the server.
func Status(ctx context.Context, a FederationAPI, w io.Writer) error {
	cur, _, err := a.Current((&api.QueryOptions{}).WithContext(ctx))
	if err != nil {
		return fmt.Errorf("reading the state of the federation: %w", err)
	}

	var b strings.Builder

	role := "origin"
	if cur.Mirror {
		role = "mirror"
	}

	fmt.Fprintf(&b, "Region:  %s (%s)\n", cur.Region, role)
	fmt.Fprintf(&b, "Origin:  %s\n", cur.Origin)
	fmt.Fprintf(&b, "Regions: %s\n", strings.Join(slices.Sorted(slices.Values(cur.Regions)), ", "))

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

	for _, warning := range cur.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", warning)
	}

	_, err = io.WriteString(w, b.String())

	return err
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
