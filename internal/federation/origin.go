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
// its token). A region that answers with an error does not fail the check.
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
//   - no region gave its pointer.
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
	)

	for _, region := range slices.Sorted(maps.Keys(apis)) {
		res, _, err := apis[region].OriginCheck((&api.WriteOptions{}).WithContext(ctx))
		if err != nil {
			fmt.Fprintf(&b, "%s: error: %v\n", region, err)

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

	_, err = io.WriteString(w, b.String())

	return warn, err
}

// pairLess reports whether a is below b: by epoch, then by version.
func pairLess(a, b api.FederationPair) bool {
	if a.Epoch != b.Epoch {
		return a.Epoch < b.Epoch
	}

	return a.Version < b.Version
}
