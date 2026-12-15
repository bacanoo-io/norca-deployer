// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
)

// UIConfig is the ui block of every agent: the web UI of Norca.
type UIConfig struct {
	// RegionURLs maps a region to the address of its web UI: the region
	// switcher of the UI links to them. Every region is its own cluster, so
	// the switcher opens the UI of the other region, which asks for a token
	// of its own. Norca ignores the entry of the agent's own region, so the
	// plans of every region can carry the same map.
	RegionURLs map[string]string `yaml:"region_urls,omitempty" json:"region_urls,omitempty"`
}

// Empty reports whether the block sets nothing: the agents then get no ui
// block.
func (u *UIConfig) Empty() bool {
	return u == nil || len(u.RegionURLs) == 0
}

// Regions returns the regions of RegionURLs in order.
func (u *UIConfig) Regions() []string {
	if u == nil {
		return nil
	}

	return slices.Sorted(maps.Keys(u.RegionURLs))
}

// validateUI checks the ui block as Norca checks it at start: every region
// is named, and every URL is an absolute http or https URL, which the UI
// opens in a link.
func (p *DeploymentPlan) validateUI() error {
	for _, region := range p.UI.Regions() {
		if region == "" {
			return errors.New("ui.region_urls: a region name is empty")
		}

		raw := p.UI.RegionURLs[region]
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("ui.region_urls: the URL of region %q (%q) is not an absolute http or https URL", region, raw)
		}
	}

	return nil
}
