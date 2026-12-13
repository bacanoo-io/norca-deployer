// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/cli/norcaapi"
	"github.com/bacanoo-io/norca/rigger/source"
)

// FederationAPI is what the program asks of the Norca API of a region: the
// state of the federation, a publish, the history of the versions, the
// origin check and the configuration binding of the region. Client is one.
type FederationAPI interface {
	Current(q *api.QueryOptions) (*api.FederationCurrent, *api.QueryMeta, error)
	Publish(req *api.FederationPublishRequest, q *api.WriteOptions) (*api.FederationPublishResponse, *api.WriteMeta, error)
	History(q *api.QueryOptions) ([]*api.FederationHistoryItem, *api.QueryMeta, error)
	OriginCheck(q *api.WriteOptions) (*api.FederationOriginCheck, *api.WriteMeta, error)
	// Binding reads the configuration binding of the region; nil when
	// there is no Binding object.
	Binding(ctx context.Context) (*BindingView, error)
}

var _ FederationAPI = (*Client)(nil)

// The configuration binding of a region: the Binding object federation of
// norca-system, of the operator norca-gitops.
const (
	bindingGroup     = "gitops.norca.io"
	bindingKind      = "Binding"
	bindingName      = "federation"
	bindingNamespace = "norca-system"
)

// BindingView is what status shows of the configuration binding of a
// region: the fields of its status under the keys the operator writes them
// with.
type BindingView struct {
	// Phase is the phase of the binding; empty while the operator has
	// written no status.
	Phase string `json:"phase"`
	// LastAppliedCommit is the revision of the package applied last,
	// e<epoch>.v<version>-<12 hex digits of the digest>.
	LastAppliedCommit string `json:"lastAppliedCommit"`
	// LastError is the error of the last run that failed.
	LastError string `json:"lastError"`
	// Older says that the binding only planned the package of the pointer,
	// as it was published as a pair that is not above the one of the applied
	// package, or in a config of another lineage, and names both.
	Older string `json:"older"`
	// Waits counts the runs in a row that waited for the package of the
	// pointer, which the region did not hold yet, and WaitSince is when the
	// first of them ran.
	Waits     int       `json:"waits"`
	WaitSince time.Time `json:"waitSince"`
	// RequestEnded says why the last sync or prune-guarded request ended
	// without what it asked for.
	RequestEnded string `json:"requestEnded"`
	// PlannedObject is the object of the package Held is of: the one the
	// last run that planned was for, which a prune-guarded request is for.
	PlannedObject string `json:"plannedObject"`
	// Held are the resources the binding holds, "<kind>/<namespace>/<name>:
	// <reason>".
	Held []string `json:"held"`
}

// Client is the federation endpoints of the Norca API and the read of the
// region's configuration binding.
type Client struct {
	*api.Federation

	objects *api.Objects
}

// NewAPI returns the client configured as the norca command configures its
// own: NORCA_ADDR, NORCA_TOKEN, NORCA_REGION and the TLS variables of the
// environment.
func NewAPI() (*Client, error) {
	return NewClient(api.DefaultConfig())
}

// NewClient returns the client of cfg.
func NewClient(cfg *api.Config) (*Client, error) {
	client, err := api.NewClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("Norca API: %w", err)
	}

	return &Client{Federation: client.Federation(), objects: client.Objects()}, nil
}

// ErrBindingForbidden is the answer to a read of the configuration binding
// that the token may not make.
var ErrBindingForbidden = errors.New("this token may not read " + bindingGroup + "/" + bindingKind + " objects in " + bindingNamespace)

// Binding reads the Binding object federation of norca-system; nil, and no
// error, when there is none. A read the token may not make is an error that
// wraps ErrBindingForbidden.
func (c *Client) Binding(ctx context.Context) (*BindingView, error) {
	q := (&api.QueryOptions{Namespace: bindingNamespace}).WithContext(ctx)

	obj, _, err := c.objects.Get(bindingGroup, bindingKind, bindingName, q)
	if err != nil {
		if respErr, ok := errors.AsType[api.UnexpectedResponseError](err); ok {
			switch respErr.StatusCode() {
			case http.StatusNotFound:
				return nil, nil
			case http.StatusForbidden:
				return nil, fmt.Errorf("%w: %w", ErrBindingForbidden, err)
			}
		}

		return nil, err
	}

	view := &BindingView{}

	if len(obj.Status) == 0 {
		return view, nil
	}

	raw, err := json.Marshal(obj.Status)
	if err != nil {
		return nil, fmt.Errorf("the status: %w", err)
	}

	if err := json.Unmarshal(raw, view); err != nil {
		return nil, fmt.Errorf("the status: %w", err)
	}

	return view, nil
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
