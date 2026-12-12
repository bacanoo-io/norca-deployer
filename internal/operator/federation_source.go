// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"sync"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/controller"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// federationSourceName is the name of the source that polls the Binding
// federation on the events of the topic Federation.
const federationSourceName = "federation-events"

// The events of the topic Federation that poll the Binding federation: the
// pointer of the region names another package, or the origin moved here.
const (
	eventFederationPointerChanged = "FederationPointerChanged"
	eventFederationOriginPromoted = "FederationOriginPromoted"
)

// federationSource polls the Binding federation when the servers of the
// region report a new pointer or a move of the origin, so that a new package
// runs without waiting for the poll interval. The poll interval stays: an
// event that is missed (no stream, a token that may not read the topic, a
// gap after a reconnect) is found by the next regular poll.
type federationSource struct{ c *bindingController }

// federationEvents is the source of the controller that polls the Binding
// federation on each FederationPointerChanged and FederationOriginPromoted.
func federationEvents(c *bindingController) controller.Source {
	return &federationSource{c: c}
}

func (s *federationSource) Name() string { return federationSourceName }

// Run watches the topic Federation until ctx ends. A poll reads the
// servers, so it runs apart from the stream: events that come during a poll
// make one more poll after it, never a queue of them.
func (s *federationSource) Run(ctx context.Context, sc *controller.SourceContext) {
	wake := make(chan struct{}, 1)

	var wg sync.WaitGroup
	defer wg.Wait()

	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			}

			s.c.pollFederation(ctx)
		}
	})

	events := &controller.EventSource{
		SourceName: federationSourceName,
		Topics:     map[api.Topic][]string{api.TopicFederation: {"*"}},
		Map: func(ev *api.Event, _ *controller.SourceContext) []controller.ObjectKey {
			if ev.Type != eventFederationPointerChanged && ev.Type != eventFederationOriginPromoted {
				return nil
			}

			s.c.logger.Debug("a federation event polls the Binding federation", "event", ev.Type, "index", ev.Index)

			select {
			case wake <- struct{}{}:
			default:
			}

			// The Binding itself is not reconciled: the poll decides.
			return nil
		},
	}
	events.Run(ctx, sc)
}

// pollFederation polls the Binding federation once, as its poll interval
// does: the poll reads the pointer and starts a run when the pointer names a
// package the binding needs. Without a registered Binding federation, or
// while a term starts (its first poll of every binding follows), nothing is
// polled.
func (c *bindingController) pollFederation(ctx context.Context) {
	name := BindingName(config.SystemNamespace, config.FederationBinding)

	spec, _, ok := c.spec(name)
	if !ok || spec.Federation == nil {
		return
	}

	rec := c.loop()
	if rec == nil {
		return
	}

	rec.PollOnce(ctx, name)
}
