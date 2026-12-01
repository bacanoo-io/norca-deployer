// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"strings"
	"testing"
)

// release.checksums_sha256 and cni.checksums_sha256 give a digest per
// platform; the single checksum_sha256 does not go with them (review
// 2026-11-28 S3).
func TestValidateChecksums(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	tests := []struct {
		name   string
		mutate func(p *DeploymentPlan)
		err    string // "" is valid
	}{
		{"release map", func(p *DeploymentPlan) {
			p.Release.ChecksumsSHA256 = map[string]string{"linux_amd64": sum, "linux_arm64_musl": strings.ToUpper(sum), "windows_amd64": sum}
		}, ""},
		{"release scalar", func(p *DeploymentPlan) { p.Release.ChecksumSHA256 = sum }, ""},
		{"release both", func(p *DeploymentPlan) {
			p.Release.ChecksumSHA256 = sum
			p.Release.ChecksumsSHA256 = map[string]string{"linux_amd64": sum}
		}, "release.checksum_sha256 and release.checksums_sha256: one of them"},
		{"release key", func(p *DeploymentPlan) { p.Release.ChecksumsSHA256 = map[string]string{"amd64": sum} }, `release.checksums_sha256: "amd64" is no platform`},
		{"release musl on windows", func(p *DeploymentPlan) { p.Release.ChecksumsSHA256 = map[string]string{"windows_amd64_musl": sum} }, "is no platform"},
		{"release digest", func(p *DeploymentPlan) { p.Release.ChecksumsSHA256 = map[string]string{"linux_amd64": "abc"} }, "release.checksums_sha256.linux_amd64 must be 64 hex characters"},
		{"cni map", func(p *DeploymentPlan) {
			p.CNI = cniOn()
			p.CNI.ChecksumsSHA256 = map[string]string{"linux_amd64": sum, "linux_arm64": sum}
		}, ""},
		{"cni both", func(p *DeploymentPlan) {
			p.CNI = cniOn()
			p.CNI.ChecksumSHA256 = sum
			p.CNI.ChecksumsSHA256 = map[string]string{"linux_amd64": sum}
		}, "cni.checksum_sha256 and cni.checksums_sha256: one of them"},
		{"cni musl key", func(p *DeploymentPlan) {
			p.CNI = cniOn()
			p.CNI.ChecksumsSHA256 = map[string]string{"linux_amd64_musl": sum}
		}, `cni.checksums_sha256: "linux_amd64_musl" is no platform`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := validPlan()
			tt.mutate(p)
			err := p.Validate()
			switch {
			case tt.err == "" && err != nil:
				t.Fatalf("valid plan rejected: %v", err)
			case tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)):
				t.Fatalf("got %v, want an error with %q", err, tt.err)
			}
		})
	}
}

// The map reads the same from YAML and HCL.
func TestChecksumsMapFormats(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	plans := map[Format]string{
		FormatYAML: "metadata: {name: prod, region: eu}\nrelease:\n  version: v0.2.0\n  checksums_sha256: {linux_amd64: " + sum + ", linux_amd64_musl: " + sum + "}\n" +
			"inventory:\n  masters:\n    - {host: 10.0.0.1, hostname: s1}\n",
		FormatHCL: "metadata {\n  name = \"prod\"\n  region = \"eu\"\n}\nrelease {\n  version = \"v0.2.0\"\n  checksums_sha256 = {\n    linux_amd64 = \"" + sum + "\"\n" +
			"    linux_amd64_musl = \"" + sum + "\"\n  }\n}\ninventory {\n  masters {\n    host = \"10.0.0.1\"\n    hostname = \"s1\"\n  }\n}\n",
	}
	for format, src := range plans {
		p, err := Parse([]byte(src), format, t.TempDir())
		if err != nil {
			t.Fatalf("%s: %v", format, err)
		}
		if got := p.Release.ChecksumsSHA256; len(got) != 2 || got["linux_amd64_musl"] != sum {
			t.Fatalf("%s: %v", format, got)
		}
	}
}

// cniOn is the CNI block of an official install after SetDefaults: Validate
// requires the download URL that SetDefaults fills for source official.
func cniOn() *CNIConfig {
	on := true
	return &CNIConfig{
		Install:         &on,
		Version:         "v1.9.1",
		Source:          ReleaseOfficial,
		DownloadBaseURL: "https://github.com/containernetworking/plugins/releases/download",
	}
}
