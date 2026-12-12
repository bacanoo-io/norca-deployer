// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package federation_test

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca-deployer/internal/federation"
)

const (
	digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// readAPI is a FederationAPI that answers Current, History and OriginCheck
// with the values it holds.
type readAPI struct {
	current *api.FederationCurrent
	history []*api.FederationHistoryItem
	check   *api.FederationOriginCheck
	err     error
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
				Region: "eu", Origin: "eu", Regions: []string{"us", "eu", "ap"},
				Pointer: &api.FederationPointer{Epoch: 1, Version: 5, Digest: digestA, Object: "1.5-" + digestA},
				Next:    api.FederationPair{Epoch: 1, Version: 6},
			},
			want: "Region:  eu (origin)\nOrigin:  eu\nRegions: ap, eu, us\nPointer: 1.5\n  digest " + digestA + "\n  object 1.5-" + digestA + "\nNext:    1.6\n",
		},
		{
			name: "mirror without a pointer",
			cur: &api.FederationCurrent{
				Region: "us", Origin: "eu", Regions: []string{"eu", "us"}, Mirror: true,
				Next: api.FederationPair{Epoch: 1, Version: 1},
			},
			want: "Region:  us (mirror)\nOrigin:  eu\nRegions: eu, us\nPointer: none\nNext:    1.1\n",
		},
		{
			name: "next pair overflows",
			cur: &api.FederationCurrent{
				Region: "eu", Origin: "eu", Regions: []string{"eu"},
				Warnings: []string{"no version can be published: the next pair would overflow"},
			},
			want: "Region:  eu (origin)\nOrigin:  eu\nRegions: eu\nPointer: none\nNext:    none\nwarning: no version can be published: the next pair would overflow\n",
		},
		{
			name: "with warnings",
			cur: &api.FederationCurrent{
				Region: "eu", Origin: "eu", Regions: []string{"eu"},
				Next:     api.FederationPair{Epoch: 2, Version: 1},
				Warnings: []string{"the pointer does not validate", "second"},
			},
			want: "Region:  eu (origin)\nOrigin:  eu\nRegions: eu\nPointer: none\nNext:    2.1\nwarning: the pointer does not validate\nwarning: second\n",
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
