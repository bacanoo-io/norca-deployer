// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package federation_test

import (
	"bytes"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca-deployer/internal/federation"
)

func checkAPI(region string, epoch, version uint64, mirror bool) *readAPI {
	p := &api.FederationPointer{Epoch: epoch, Version: version, Digest: digestA, Object: "o"}

	return &readAPI{check: &api.FederationOriginCheck{Region: region, Pointer: p, Mirror: mirror}}
}

// federationOf makes regions the regions of the federation as every region
// of apis that answers lists them; without regions, the regions of apis.
func federationOf(apis map[string]federation.FederationAPI, regions ...string) map[string]federation.FederationAPI {
	if len(regions) == 0 {
		regions = slices.Sorted(maps.Keys(apis))
	}

	for region, a := range apis {
		a.(*readAPI).current = &api.FederationCurrent{Region: region, Regions: regions}
	}

	return apis
}

func TestOriginCheck(t *testing.T) {
	t.Parallel()

	three := func() map[string]federation.FederationAPI {
		return federationOf(map[string]federation.FederationAPI{
			"us": checkAPI("us", 1, 3, true),
			"eu": checkAPI("eu", 1, 5, false),
			"ap": checkAPI("ap", 1, 5, true),
		})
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
			// The pointer of a region that did not answer may be the
			// highest: the check cannot say that nothing is lost.
			name: "region with an error is a warning", to: "ap", wantWarn: true,
			apis: federationOf(map[string]federation.FederationAPI{
				"ap": checkAPI("ap", 1, 5, true),
				"us": &readAPI{err: errors.New("connection refused")},
			}),
			want: "ap: 1.5 mirror\nus: error: connection refused\n" +
				"warning: us answered with an error, so the highest pointer is unknown\n",
		},
		{
			// A token of another region is refused, not unreachable.
			name: "refused token is an error, not unreachable", to: "ap", wantWarn: true,
			apis: federationOf(map[string]federation.FederationAPI{
				"ap": checkAPI("ap", 1, 5, true),
				"eu": &readAPI{err: errors.New("Unexpected response code: 403 (ACL token not found)")},
			}),
			want: "ap: 1.5 mirror\neu: error: Unexpected response code: 403 (ACL token not found)\n" +
				"warning: eu answered with an error, so the highest pointer is unknown\n",
		},
		{
			// Only the target was asked: it is compared with itself.
			name: "regions without a token are named", to: "eu", wantWarn: true,
			apis: federationOf(map[string]federation.FederationAPI{"eu": checkAPI("eu", 1, 3, false)}, "ap", "eu", "us"),
			want: "ap: not asked\neu: 1.3 origin\nus: not asked\n" +
				"warning: ap, us were not asked (no token for them), so the highest pointer is unknown\n",
		},
		{
			name: "not asked and not answered, and to is behind", to: "us", wantWarn: true,
			apis: federationOf(map[string]federation.FederationAPI{
				"eu": checkAPI("eu", 1, 5, false),
				"sa": &readAPI{err: errors.New("timeout")},
				"us": checkAPI("us", 1, 3, true),
			}, "ap", "eu", "sa", "us"),
			want: "ap: not asked\neu: 1.5 origin\nsa: error: timeout\nus: 1.3 mirror\n" +
				"warning: us holds 1.3, below the highest pointer 1.5 (eu); the origin would lose versions\n" +
				"warning: ap was not asked (no token for it), so the highest pointer is unknown\n" +
				"warning: sa answered with an error, so the highest pointer is unknown\n",
		},
		{
			// The list comes from any region that gives it.
			name: "the regions as another region lists them", to: "us", wantWarn: true,
			apis: func() map[string]federation.FederationAPI {
				apis := federationOf(map[string]federation.FederationAPI{
					"eu": checkAPI("eu", 1, 5, false),
					"us": checkAPI("us", 1, 5, true),
				}, "ap", "eu", "us")
				apis["us"].(*readAPI).current = nil

				return apis
			}(),
			want: "ap: not asked\neu: 1.5 origin\nus: 1.5 mirror\n" +
				"warning: ap was not asked (no token for it), so the highest pointer is unknown\n",
		},
		{
			name: "no region lists the regions", to: "us", wantWarn: true,
			apis: map[string]federation.FederationAPI{
				"eu": checkAPI("eu", 1, 5, false),
				"us": checkAPI("us", 1, 5, true),
			},
			want: "eu: 1.5 origin\nus: 1.5 mirror\n" +
				"warning: no region gave the regions of the federation, so a region that was not asked may hold a higher pointer\n",
		},
		{
			name: "to holds no pointer", to: "us", wantWarn: true,
			apis: federationOf(map[string]federation.FederationAPI{
				"eu": checkAPI("eu", 1, 5, false),
				"us": &readAPI{check: &api.FederationOriginCheck{Region: "us", Mirror: true}},
			}),
			want: "eu: 1.5 origin\nus: no pointer mirror\nwarning: us holds no pointer\n",
		},
		{
			name: "to answers with an error", to: "us", wantWarn: true,
			apis: federationOf(map[string]federation.FederationAPI{
				"eu": checkAPI("eu", 1, 5, false),
				"us": &readAPI{err: errors.New("timeout")},
			}),
			want: "eu: 1.5 origin\nus: error: timeout\nwarning: us answered with an error, so its pointer is unknown\n",
		},
		{
			name: "epoch outranks version", to: "eu", wantWarn: true,
			apis: federationOf(map[string]federation.FederationAPI{
				"eu": checkAPI("eu", 1, 9, false),
				"us": checkAPI("us", 2, 1, true),
			}),
			want: "eu: 1.9 origin\nus: 2.1 mirror\n" +
				"warning: eu holds 1.9, below the highest pointer 2.1 (us); the origin would lose versions\n",
		},
		{
			name: "warnings of the regions are printed", to: "ap",
			apis: federationOf(map[string]federation.FederationAPI{
				"ap": checkAPI("ap", 1, 5, true),
				"eu": &readAPI{check: &api.FederationOriginCheck{
					Region: "eu", Pointer: &api.FederationPointer{Epoch: 1, Version: 5, Digest: digestA, Object: "o"},
					Warnings: []string{"the next pair would overflow"},
				}},
			}),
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
