// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// The keys of checksums_sha256: the platform part of the names of the
// release archives, <os>_<arch> with _musl for the musl build of Linux
// (norca_<version>_linux_arm64_musl.tar.gz); the CNI plugins are Linux only
// and have no musl build.
var (
	releasePlatformRe = regexp.MustCompile(`^(linux_(amd64|arm64|arm|386)(_musl)?|windows_(amd64|arm64|386))$`)
	cniPlatformRe     = regexp.MustCompile(`^linux_(amd64|arm64|arm|386)$`)
)

// validateChecksums checks the digests of setting (release, cni): the
// single checksum_sha256 or checksums_sha256, one per platform, not both.
// Whether the single one serves one platform only is known once the
// platforms of the nodes are (the artifact resolver refuses a second one).
func validateChecksums(setting, one string, perPlatform map[string]string, keyRe *regexp.Regexp, example string) error {
	if one != "" && !sha256Re.MatchString(strings.ToLower(one)) {
		return fmt.Errorf("%s.checksum_sha256 must be 64 hex characters", setting)
	}
	if len(perPlatform) == 0 {
		return nil
	}
	if one != "" {
		return fmt.Errorf("%[1]s.checksum_sha256 and %[1]s.checksums_sha256: one of them (checksums_sha256 has a digest per platform)", setting)
	}
	for _, k := range slices.Sorted(maps.Keys(perPlatform)) {
		if !keyRe.MatchString(k) {
			return fmt.Errorf("%s.checksums_sha256: %s is no platform (keys like %s)", setting, shownKey(k, perPlatform[k]), example)
		}
		if !sha256Re.MatchString(strings.ToLower(perPlatform[k])) {
			return fmt.Errorf("%s.checksums_sha256.%s must be 64 hex characters", setting, k)
		}
	}
	return nil
}
