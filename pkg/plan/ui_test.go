// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"maps"
	"strings"
	"testing"
)

// The ui block reads the same from YAML, JSON and HCL: a map from a region
// to the address of its web UI. An entry of the plan's own region is taken,
// as Norca ignores it, so every region's plan can carry the same map.
func TestUIRegionURLsDecode(t *testing.T) {
	t.Parallel()

	head := "metadata: {region: eu-1}\ninventory:\n  masters:\n    - host: 10.0.0.1\n"
	hclHead := "metadata {\n  region = \"eu-1\"\n}\n\ninventory {\n  masters {\n    host = \"10.0.0.1\"\n  }\n}\n"
	want := map[string]string{"eu-1": "https://eu-1.example.com:4646/ui", "us.east": "http://10.0.2.11:4646"}

	for name, tc := range map[string]struct {
		format Format
		data   string
	}{
		"yaml": {FormatYAML, head + "ui:\n  region_urls:\n    eu-1: https://eu-1.example.com:4646/ui\n    us.east: http://10.0.2.11:4646\n"},
		"json": {FormatJSON, `{"metadata": {"region": "eu-1"}, "inventory": {"masters": [{"host": "10.0.0.1"}]}, ` +
			`"ui": {"region_urls": {"eu-1": "https://eu-1.example.com:4646/ui", "us.east": "http://10.0.2.11:4646"}}}`},
		"hcl": {FormatHCL, hclHead + "ui {\n  region_urls = {\n    \"eu-1\"    = \"https://eu-1.example.com:4646/ui\"\n" +
			"    \"us.east\" = \"http://10.0.2.11:4646\"\n  }\n}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, err := Parse([]byte(tc.data), tc.format, "")
			if err != nil {
				t.Fatal(err)
			}
			if p.UI == nil || !maps.Equal(p.UI.RegionURLs, want) {
				t.Fatalf("ui %+v, want region_urls %v", p.UI, want)
			}
		})
	}
}

// Every entry of ui.region_urls names a region and an absolute http or
// https URL, as Norca checks it: the UI opens it in a link.
func TestValidateUIRegionURLs(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		urls map[string]string
		want string // "": valid
	}{
		"none":                {nil, ""},
		"https and http":      {map[string]string{"eu-2": "https://eu-2.example.com:4646/ui/", "us-1": "http://10.0.2.11:4646"}, ""},
		"the own region":      {map[string]string{"global": "https://global.example.com"}, ""},
		"an empty region":     {map[string]string{"": "https://x.example.com"}, `ui.region_urls: the region "" is no region name`},
		"a control character": {map[string]string{"eu\a": "https://x.example.com"}, `ui.region_urls: the region "eu\a" is no region name`},
		"${ in a region":      {map[string]string{"${a}": "https://x.example.com"}, `ui.region_urls: the region "${a}" is no region name`},
		"${ in a URL":         {map[string]string{"eu-2": "https://x.example.com/ui/${a}"}, `ui.region_urls: the URL of region "eu-2" ("https://x.example.com/ui/${a}") holds ${ or %{, which the configuration of the agents reads as a template`},
		"%{ in a URL":         {map[string]string{"eu-2": "https://x.example.com/ui/%{a}"}, `ui.region_urls: the URL of region "eu-2" ("https://x.example.com/ui/%{a}") holds ${ or %{, which the configuration of the agents reads as a template`},
		"quotes in a URL":     {map[string]string{"eu-2": `https://x.example.com/ui/"a"\b?c=é`}, ""},
		"a relative URL":      {map[string]string{"eu-2": "/ui/"}, `ui.region_urls: the URL of region "eu-2" ("/ui/") is not an absolute http or https URL`},
		"another scheme":      {map[string]string{"eu-2": "javascript:alert(1)"}, `ui.region_urls: the URL of region "eu-2" ("javascript:alert(1)") is not an absolute http or https URL`},
		"no host":             {map[string]string{"eu-2": "https:///ui"}, `ui.region_urls: the URL of region "eu-2" ("https:///ui") is not an absolute http or https URL`},
		"a URL that is wrong": {map[string]string{"eu-2": "http://[::1"}, `ui.region_urls: the URL of region "eu-2" ("http://[::1") is not an absolute http or https URL`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p := validPlan()
			p.UI = &UIConfig{RegionURLs: tc.urls}
			err := p.Validate()
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}
