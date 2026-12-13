// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package federation_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca-deployer/internal/federation"
)

const (
	digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// readAPI is a FederationAPI that answers Current, History, OriginCheck and
// Binding with the values it holds.
type readAPI struct {
	current    *api.FederationCurrent
	history    []*api.FederationHistoryItem
	check      *api.FederationOriginCheck
	binding    *federation.BindingView
	bindingErr error
	err        error
}

func (r *readAPI) Binding(context.Context) (*federation.BindingView, error) {
	return r.binding, r.bindingErr
}

func (r *readAPI) Current(*api.QueryOptions) (*api.FederationCurrent, *api.QueryMeta, error) {
	return r.current, &api.QueryMeta{}, r.err
}

func (r *readAPI) Publish(*api.FederationPublishRequest, *api.WriteOptions) (*api.FederationPublishResponse, *api.WriteMeta, error) {
	return nil, nil, errors.New("not expected")
}

func (r *readAPI) History(*api.QueryOptions) ([]*api.FederationHistoryItem, *api.QueryMeta, error) {
	return r.history, &api.QueryMeta{}, r.err
}

func (r *readAPI) OriginCheck(*api.WriteOptions) (*api.FederationOriginCheck, *api.WriteMeta, error) {
	return r.check, &api.WriteMeta{}, r.err
}

func TestStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cur  *api.FederationCurrent
		want string
	}{
		{
			name: "with a pointer",
			cur: &api.FederationCurrent{
				Region: "eu", Origin: "eu", Regions: []string{"us", "eu", "ap"}, Lineage: "6f1c0c1e-5a0b-4d0e-9d3a-0a1b2c3d4e5f",
				Pointer: &api.FederationPointer{Epoch: 1, Version: 5, Digest: digestA, Object: "1.5-" + digestA},
				Next:    api.FederationPair{Epoch: 1, Version: 6},
			},
			want: "Region:  eu (origin)\nOrigin:  eu\nRegions: ap, eu, us\nLineage: 6f1c0c1e-5a0b-4d0e-9d3a-0a1b2c3d4e5f\nPointer: 1.5\n  digest " + digestA + "\n  object 1.5-" + digestA + "\nNext:    1.6\nBinding: not written yet\n",
		},
		{
			name: "mirror without a pointer",
			cur: &api.FederationCurrent{
				Region: "us", Origin: "eu", Regions: []string{"eu", "us"}, Mirror: true,
				Next: api.FederationPair{Epoch: 1, Version: 1},
			},
			want: "Region:  us (mirror)\nOrigin:  eu\nRegions: eu, us\nLineage: none\nPointer: none\nNext:    1.1\nBinding: not written yet\n",
		},
		{
			name: "next pair overflows",
			cur: &api.FederationCurrent{
				Region: "eu", Origin: "eu", Regions: []string{"eu"},
				Warnings: []string{"no version can be published: the next pair would overflow"},
			},
			want: "Region:  eu (origin)\nOrigin:  eu\nRegions: eu\nLineage: none\nPointer: none\nNext:    none\nBinding: not written yet\nwarning: no version can be published: the next pair would overflow\n",
		},
		{
			name: "with warnings",
			cur: &api.FederationCurrent{
				Region: "eu", Origin: "eu", Regions: []string{"eu"},
				Next:     api.FederationPair{Epoch: 2, Version: 1},
				Warnings: []string{"the pointer does not validate", "second"},
			},
			want: "Region:  eu (origin)\nOrigin:  eu\nRegions: eu\nLineage: none\nPointer: none\nNext:    2.1\nBinding: not written yet\nwarning: the pointer does not validate\nwarning: second\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			if err := federation.Status(t.Context(), &readAPI{current: tt.cur}, &out); err != nil {
				t.Fatal(err)
			}

			if out.String() != tt.want {
				t.Errorf("output:\n%s\nwant:\n%s", out.String(), tt.want)
			}
		})
	}
}

func TestStatus_Error(t *testing.T) {
	t.Parallel()

	err := federation.Status(t.Context(), &readAPI{err: errors.New("down")}, &bytes.Buffer{})
	if err == nil {
		t.Fatal("no error")
	}
}

// Status also shows the configuration binding of the region: its phase, the
// revision it applied last, its last error and each resource it holds.
func TestStatus_ShowsBinding(t *testing.T) {
	t.Parallel()

	cur := &api.FederationCurrent{
		Region: "us", Origin: "eu", Regions: []string{"eu", "us"}, Mirror: true,
		Pointer: &api.FederationPointer{Epoch: 1, Version: 3, Digest: digestA, Object: "1.3-" + digestA},
		Next:    api.FederationPair{Epoch: 1, Version: 4},
	}
	head := "Region:  us (mirror)\nOrigin:  eu\nRegions: eu, us\nLineage: none\nPointer: 1.3\n  digest " + digestA + "\n  object 1.3-" + digestA + "\nNext:    1.4\n"

	tests := []struct {
		name    string
		binding *federation.BindingView
		want    string
	}{
		{
			name: "out of sync with an error and held resources",
			binding: &federation.BindingView{
				Phase:             "OutOfSync",
				LastAppliedCommit: "e1.v2-aaaaaaaaaaaa",
				LastError:         "the package of e1.v3-aaaaaaaaaaaa is not signed by a trusted key",
				PlannedObject:     "1.2-sha256:aaaa",
				Held:              []string{"namespace/team: namespace", "NodeGroup/default/web: lowers the bounds of the NodeGroup below its size"},
			},
			want: head + "Binding: OutOfSync\nApplied: e1.v2-aaaaaaaaaaaa\n" +
				"Error:   the package of e1.v3-aaaaaaaaaaaa is not signed by a trusted key\n" +
				"Planned: 1.2-sha256:aaaa\n" +
				"Held:    namespace/team: namespace\nHeld:    NodeGroup/default/web: lowers the bounds of the NodeGroup below its size\n",
		},
		{
			name:    "in sync",
			binding: &federation.BindingView{Phase: "InSync", LastAppliedCommit: "e1.v3-aaaaaaaaaaaa"},
			want:    head + "Binding: InSync\nApplied: e1.v3-aaaaaaaaaaaa\n",
		},
		{
			name: "a wait for the package, and a request that ended",
			binding: &federation.BindingView{Phase: "Failed", LastAppliedCommit: "e1.v2-aaaaaaaaaaaa", LastError: "fetching the package",
				Waits: 6, WaitSince: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC), RequestEnded: "sync_request \"s1\" was asked for e1.v2: ask again"},
			want: head + "Binding: Failed\nApplied: e1.v2-aaaaaaaaaaaa\nError:   fetching the package\n" +
				"Waiting: 6 runs waited for the package since 2026-12-13T10:00:00Z\n" +
				"Request: sync_request \"s1\" was asked for e1.v2: ask again\n",
		},
		{
			name:    "one wait",
			binding: &federation.BindingView{Phase: "Failed", Waits: 1, WaitSince: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)},
			want:    head + "Binding: Failed\nApplied: none\nWaiting: 1 run waited for the package since 2026-12-13T10:00:00Z\n",
		},
		{
			name: "a package older than the applied one",
			binding: &federation.BindingView{Phase: "OutOfSync", LastAppliedCommit: "e1.v9-bbbbbbbbbbbb",
				Older: "the package of the pointer 2.3 (e2.v3-aaaaaaaaaaaa) was published as 1.3, which is not above 1.9"},
			want: head + "Binding: OutOfSync\nApplied: e1.v9-bbbbbbbbbbbb\n" +
				"Older:   the package of the pointer 2.3 (e2.v3-aaaaaaaaaaaa) was published as 1.3, which is not above 1.9\n",
		},
		{
			name:    "no status yet",
			binding: &federation.BindingView{},
			want:    head + "Binding: no status yet (norca-gitops has not run it)\nApplied: none\n",
		},
		{
			name: "no object",
			want: head + "Binding: not written yet\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			if err := federation.Status(t.Context(), &readAPI{current: cur, binding: tt.binding}, &out); err != nil {
				t.Fatal(err)
			}

			if out.String() != tt.want {
				t.Errorf("output:\n%s\nwant:\n%s", out.String(), tt.want)
			}
		})
	}
}

// A Binding that can't be read is one "Binding:" line that says why; the
// rest of the status is printed as always, and Status does not fail.
func TestStatus_BindingError(t *testing.T) {
	t.Parallel()

	cur := &api.FederationCurrent{
		Region: "eu", Origin: "eu", Regions: []string{"eu"},
		Next:     api.FederationPair{Epoch: 1, Version: 1},
		Warnings: []string{"a warning"},
	}
	head := "Region:  eu (origin)\nOrigin:  eu\nRegions: eu\nLineage: none\nPointer: none\nNext:    1.1\n"

	tests := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "forbidden",
			err:  fmt.Errorf("%w: Unexpected response code: 403 (Permission denied)", federation.ErrBindingForbidden),
			want: "Binding: this token may not read gitops.norca.io/Binding objects in norca-system (the Binding norca-system/federation)\n",
		},
		{
			name: "another error",
			err:  errors.New("Unexpected response code: 500 (the store\nis down)"),
			want: "Binding: cannot be read: Unexpected response code: 500 (the store is down)\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			if err := federation.Status(t.Context(), &readAPI{current: cur, bindingErr: tt.err}, &out); err != nil {
				t.Fatal(err)
			}

			if want := head + tt.want + "warning: a warning\n"; out.String() != want {
				t.Errorf("output:\n%s\nwant:\n%s", out.String(), want)
			}
		})
	}
}

func TestHistory(t *testing.T) {
	t.Parallel()

	at := func(h int) time.Time { return time.Date(2026, 12, 12, h, 0, 0, 0, time.UTC) }
	item := func(e, v uint64, signer, msg string, h int) *api.FederationHistoryItem {
		it := &api.FederationHistoryItem{Pair: api.FederationPair{Epoch: e, Version: v}}
		it.Signer, it.Message, it.Time = signer, msg, at(h)

		return it
	}

	a := &readAPI{history: []*api.FederationHistoryItem{
		item(2, 1, "sha256:k1", "moved the origin", 12),
		item(1, 5, "sha256:k1,sha256:k2", "", 11),
		item(1, 4, "sha256:k1", "the team namespace", 10),
	}}

	want := "2.1  2026-12-12T12:00:00Z  sha256:k1  moved the origin\n" +
		"1.5  2026-12-12T11:00:00Z  sha256:k1,sha256:k2\n" +
		"1.4  2026-12-12T10:00:00Z  sha256:k1  the team namespace\n"

	var out bytes.Buffer

	if err := federation.History(t.Context(), a, &out); err != nil {
		t.Fatal(err)
	}

	if out.String() != want {
		t.Errorf("output:\n%s\nwant:\n%s", out.String(), want)
	}

	out.Reset()

	if err := federation.History(t.Context(), &readAPI{}, &out); err != nil {
		t.Fatal(err)
	}

	if out.String() != "no versions published\n" {
		t.Errorf("empty history: %q", out.String())
	}
}
