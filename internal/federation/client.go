// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package federation

import (
	"fmt"
	"log/slog"

	"github.com/bacanoo-io/norca/norca/api"
	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/cli/norcaapi"
	"github.com/bacanoo-io/norca/rigger/source"
)

// FederationAPI is what the program asks of the federation endpoints of the
// Norca API: the state of the federation in a region, a publish, the
// history of the versions and the origin check. The api.Federation client
// is one.
type FederationAPI interface {
	Current(q *api.QueryOptions) (*api.FederationCurrent, *api.QueryMeta, error)
	Publish(req *api.FederationPublishRequest, q *api.WriteOptions) (*api.FederationPublishResponse, *api.WriteMeta, error)
	History(q *api.QueryOptions) ([]*api.FederationHistoryItem, *api.QueryMeta, error)
	OriginCheck(q *api.WriteOptions) (*api.FederationOriginCheck, *api.WriteMeta, error)
}

var _ FederationAPI = (*api.Federation)(nil)

// NewAPI returns the federation endpoints of the Norca API configured as
// the norca command configures its client: NORCA_ADDR, NORCA_TOKEN,
// NORCA_REGION and the TLS variables of the environment.
func NewAPI() (*api.Federation, error) {
	client, err := api.NewClient(api.DefaultConfig())
	if err != nil {
		return nil, fmt.Errorf("Norca API: %w", err)
	}

	return client.Federation(), nil
}

// NewEngine returns the Rigger engine a configuration package is vendored
// and checked with: the decoders, the checker and the kinds of Norca's API,
// as the rigger command and the servers have them, and fetcher for the
// modules and parts of sources. It has no cluster: the servers check the
// required version of the stack against the regions themselves.
func NewEngine(logger *slog.Logger, fetcher source.Fetcher) (*rigger.Engine, error) {
	opts := []rigger.Option{
		rigger.WithJobDecoder(norcaapi.JobDecoder{}),
		rigger.WithResourceDecoder(norcaapi.ResourceDecoder{}),
		rigger.WithResourceChecker(norcaapi.ResourceChecker{}),
		rigger.WithKinds(norcaapi.Kinds()...),
	}
	if logger != nil {
		opts = append(opts, rigger.WithLogger(logger))
	}

	if fetcher != nil {
		opts = append(opts, rigger.WithFetcher(fetcher))
	}

	return rigger.New(opts...)
}
