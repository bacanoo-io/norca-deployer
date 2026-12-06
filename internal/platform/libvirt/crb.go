// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// crbEnabled is true when an enabled repository of dnf is CRB (crb on
// Rocky Linux, AlmaLinux and CentOS Stream, codeready-builder-for-rhel-*
// on RHEL).
const crbEnabled = "dnf repolist --enabled 2>/dev/null | awk '{ print $1 }' | grep -Eiq '^(crb|codeready-builder)'"

// CRBStep enables the CRB repository of a node of the RHEL family, where
// libvirt-devel comes from, unless an enabled repository is CRB already:
// on RHEL with subscription-manager, elsewhere with the config-manager of
// dnf (dnf-plugins-core on dnf 4, installed first when it is missing).
func CRBStep(f *host.Facts) step.Step {
	var apply string
	if f.OSID == "rhel" {
		major, _, _ := strings.Cut(f.OSVersion, ".")
		if _, err := strconv.Atoi(major); err != nil {
			apply = "die " + connector.ShellQuote("the CRB repository of RHEL "+f.OSVersion+" is not known: enable it yourself") + "\n"
		} else {
			apply = "subscription-manager repos --enable codeready-builder-for-rhel-" + major + "-" + config.RPMArch(f.Arch) + "-rpms >/dev/null\n"
		}
	} else {
		apply = "if dnf --version 2>/dev/null | head -n 1 | grep -q '^dnf5'; then\n" +
			"  dnf config-manager setopt crb.enabled=1\n" +
			"else\n" +
			"  if ! dnf config-manager --help >/dev/null 2>&1; then\n" +
			"    dnf -y -q install dnf-plugins-core\n" +
			"  fi\n" +
			"  dnf config-manager --set-enabled crb\n" +
			"fi\n"
	}
	return step.Step{
		Name:  "libvirt CRB repository",
		Check: crbEnabled,
		Apply: apply +
			crbEnabled + " || die 'the CRB repository is still not enabled'\n" +
			"log 'CRB repository enabled (libvirt.enable_crb)'",
	}
}
