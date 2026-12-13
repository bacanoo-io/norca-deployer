// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package federation

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/api"
)

// OriginCheck asks every region of apis (by region name, each with its own
// client and token) for its pointer and prints, in region order, each answer
// as "<region>: <epoch>.<version> origin|mirror", "<region>: no pointer ..."
// or "<region>: error: <error>" (a region that is down, or one that refused
// its token). The regions of the federation come from the regions asked
// (originRegions); one of them that has no client in apis is printed as
// "<region>: not asked".
//
// The warnings of a region's answer follow its line as "warning: <region>:
// <text>". They do not set warn by themselves: the answer has no stable
// marker for a next pair that would overflow.
//
// It reports warn, and prints a "warning:" line, when moving the origin to
// region to would lose published versions or cannot be judged:
//   - to holds a pointer below the highest pair among the answers (epoch
//     first, then version), naming the regions that hold the highest;
//   - to holds no pointer;
//   - to answered with an error;
//   - no region gave its pointer;
//   - a region of the federation was not asked, or answered with an error:
//     its pointer may be the highest, so each such region is named;
//   - no region gave the regions of the federation, so the regions that
//     were not asked are not known.
//
// It returns an error when to has no client in apis.
func OriginCheck(ctx context.Context, to string, apis map[string]FederationAPI, w io.Writer) (warn bool, err error) {
	if _, ok := apis[to]; !ok {
		return false, fmt.Errorf("no client for region %s: the check needs its token", to)
	}

	var (
		b        strings.Builder
		answers  = map[string]*api.FederationOriginCheck{}
		highest  api.FederationPair
		answered bool
		// The regions whose pointer the check does not know, but for to,
		// which has a warning of its own.
		notAsked, failed []string
	)

	regions, listed := originRegions(ctx, apis)

	for _, region := range regions {
		a, asked := apis[region]
		if !asked {
			fmt.Fprintf(&b, "%s: not asked\n", region)

			notAsked = append(notAsked, region)

			continue
		}

		res, _, err := a.OriginCheck((&api.WriteOptions{}).WithContext(ctx))
		if err != nil {
			fmt.Fprintf(&b, "%s: error: %v\n", region, err)

			if region != to {
				failed = append(failed, region)
			}

			continue
		}

		answered = true
		answers[region] = res

		role := "origin"
		if res.Mirror {
			role = "mirror"
		}

		if p := res.Pointer; p != nil {
			fmt.Fprintf(&b, "%s: %d.%d %s\n", region, p.Epoch, p.Version, role)

			if pairLess(highest, api.FederationPair{Epoch: p.Epoch, Version: p.Version}) {
				highest = api.FederationPair{Epoch: p.Epoch, Version: p.Version}
			}
		} else {
			fmt.Fprintf(&b, "%s: no pointer %s\n", region, role)
		}

		for _, w := range res.Warnings {
			fmt.Fprintf(&b, "warning: %s: %s\n", region, w)
		}
	}

	warning := func(format string, args ...any) {
		warn = true

		fmt.Fprintf(&b, "warning: "+format+"\n", args...)
	}

	switch res, ok := answers[to]; {
	case !answered:
		warning("no region gave its pointer")
	case !ok:
		warning("%s answered with an error, so its pointer is unknown", to)
	case res.Pointer == nil:
		warning("%s holds no pointer", to)
	case pairLess(api.FederationPair{Epoch: res.Pointer.Epoch, Version: res.Pointer.Version}, highest):
		var holders []string

		for _, region := range slices.Sorted(maps.Keys(answers)) {
			if p := answers[region].Pointer; p != nil && p.Epoch == highest.Epoch && p.Version == highest.Version {
				holders = append(holders, region)
			}
		}

		warning("%s holds %d.%d, below the highest pointer %d.%d (%s); the origin would lose versions",
			to, res.Pointer.Epoch, res.Pointer.Version, highest.Epoch, highest.Version, strings.Join(holders, ", "))
	}

	// The highest pair is the highest of the answers only: a region that
	// gave none may hold a higher one. With no answer at all that is said
	// above.
	if answered {
		switch len(notAsked) {
		case 0:
		case 1:
			warning("%s was not asked (no token for it), so the highest pointer is unknown", notAsked[0])
		default:
			warning("%s were not asked (no token for them), so the highest pointer is unknown", strings.Join(notAsked, ", "))
		}

		if len(failed) > 0 {
			warning("%s answered with an error, so the highest pointer is unknown", strings.Join(failed, ", "))
		}

		if !listed {
			warning("no region gave the regions of the federation, so a region that was not asked may hold a higher pointer")
		}
	}

	_, err = io.WriteString(w, b.String())

	return warn, err
}

// originRegions returns, sorted, the regions of the federation as the
// regions of apis list them (every list that is given counts: a region may
// not know a new one yet) together with the regions of apis. listed is false
// when no region gave a list: the regions are then those of apis only.
func originRegions(ctx context.Context, apis map[string]FederationAPI) (regions []string, listed bool) {
	set := map[string]struct{}{}

	for region, a := range apis {
		set[region] = struct{}{}

		cur, _, err := a.Current((&api.QueryOptions{}).WithContext(ctx))
		if err != nil || cur == nil || len(cur.Regions) == 0 {
			continue
		}

		listed = true

		for _, r := range cur.Regions {
			set[r] = struct{}{}
		}
	}

	return slices.Sorted(maps.Keys(set)), listed
}

// pairLess reports whether a is below b: by epoch, then by version.
func pairLess(a, b api.FederationPair) bool {
	if a.Epoch != b.Epoch {
		return a.Epoch < b.Epoch
	}

	return a.Version < b.Version
}
