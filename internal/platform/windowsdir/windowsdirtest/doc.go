// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package windowsdirtest runs the commands of windowsdir on this machine, for
// the tests with the build tag pwshlocal. They need Windows PowerShell 5.1 and
// no administrator rights: the current user stands for the Administrators, and
// every directory is below a temporary one.
package windowsdirtest
