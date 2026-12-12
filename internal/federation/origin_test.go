// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package federation_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca-deployer/internal/federation"
)

func checkAPI(region string, epoch, version uint64, mirror bool) *readAPI {
	p := &api.FederationPointer{Epoch: epoch, Version: version, Digest: digestA, Object: "o"}

	return &readAPI{check: &api.FederationOriginCheck{Region: region, Pointer: p, Mirror: mirror}}
}

func TestOriginCheck(t *testing.T) {
	t.Parallel()

	three := func() map[string]federation.FederationAPI {
		return map[string]federation.FederationAPI{
			"us": checkAPI("us", 1, 3, true),
			"eu": checkAPI("eu", 1, 5, false),
			"ap": checkAPI("ap", 1, 5, true),
		}
	}

	tests := []struct {
		name     string
		to       string
		apis     map[string]federation.FederationAPI
		wantWarn bool
		want     string
	}{
		{
			name: "to is behind", to: "us", apis: three(), wantWarn: true,
			want: "ap: 1.5 mirror\neu: 1.5 origin\nus: 1.3 mirror\n" +
				"warning: us holds 1.3, below the highest pointer 1.5 (ap, eu); the origin would lose versions\n",
		},
		{
			name: "to holds the highest", to: "ap", apis: three(),
			want: "ap: 1.5 mirror\neu: 1.5 origin\nus: 1.3 mirror\n",
		},
		{
			name: "region with an error is not a warning",
			to:   "ap",
			apis: map[string]federation.FederationAPI{
				"ap": checkAPI("ap", 1, 5, true),
				"us": &readAPI{err: errors.New("connection refused")},
			},
			want: "ap: 1.5 mirror\nus: error: connection refused\n",
		},
		{
			// A token of another region is refused, not unreachable.
			name: "refused token is an error, not unreachable",
			to:   "ap",
			apis: map[string]federation.FederationAPI{
				"ap": checkAPI("ap", 1, 5, true),
				"eu": &readAPI{err: errors.New("Unexpected response code: 403 (ACL token not found)")},
			},
			want: "ap: 1.5 mirror\neu: error: Unexpected response code: 403 (ACL token not found)\n",
		},
		{
			name: "to holds no pointer", to: "us", wantWarn: true,
			apis: map[string]federation.FederationAPI{
				"eu": checkAPI("eu", 1, 5, false),
				"us": &readAPI{check: &api.FederationOriginCheck{Region: "us", Mirror: true}},
			},
			want: "eu: 1.5 origin\nus: no pointer mirror\nwarning: us holds no pointer\n",
		},
		{
			name: "to answers with an error", to: "us", wantWarn: true,
			apis: map[string]federation.FederationAPI{
				"eu": checkAPI("eu", 1, 5, false),
				"us": &readAPI{err: errors.New("timeout")},
			},
			want: "eu: 1.5 origin\nus: error: timeout\nwarning: us answered with an error, so its pointer is unknown\n",
		},
		{
			name: "epoch outranks version", to: "eu", wantWarn: true,
			apis: map[string]federation.FederationAPI{
				"eu": checkAPI("eu", 1, 9, false),
				"us": checkAPI("us", 2, 1, true),
			},
			want: "eu: 1.9 origin\nus: 2.1 mirror\n" +
				"warning: eu holds 1.9, below the highest pointer 2.1 (us); the origin would lose versions\n",
		},
		{
			name: "warnings of the regions are printed", to: "ap",
			apis: map[string]federation.FederationAPI{
				"ap": checkAPI("ap", 1, 5, true),
				"eu": &readAPI{check: &api.FederationOriginCheck{
					Region: "eu", Pointer: &api.FederationPointer{Epoch: 1, Version: 5, Digest: digestA, Object: "o"},
					Warnings: []string{"the next pair would overflow"},
				}},
			},
			want: "ap: 1.5 mirror\neu: 1.5 origin\nwarning: eu: the next pair would overflow\n",
		},
		{
			name: "no region gives its pointer", to: "us", wantWarn: true,
			apis: map[string]federation.FederationAPI{
				"eu": &readAPI{err: errors.New("down")},
				"us": &readAPI{err: errors.New("down")},
			},
			want: "eu: error: down\nus: error: down\nwarning: no region gave its pointer\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			warn, err := federation.OriginCheck(t.Context(), tt.to, tt.apis, &out)
			if err != nil {
				t.Fatal(err)
			}

			if warn != tt.wantWarn {
				t.Errorf("warn %v, want %v", warn, tt.wantWarn)
			}

			if out.String() != tt.want {
				t.Errorf("output:\n%s\nwant:\n%s", out.String(), tt.want)
			}
		})
	}
}

func TestOriginCheck_ToWithoutToken(t *testing.T) {
	t.Parallel()

	_, err := federation.OriginCheck(t.Context(), "us", map[string]federation.FederationAPI{"eu": checkAPI("eu", 1, 5, false)}, &bytes.Buffer{})
	if err == nil {
		t.Fatal("no error for a target without a client")
	}
}
