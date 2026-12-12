// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package riggerdeps keeps the Rigger modules in go.mod until the
// norca-federation program imports them.
package riggerdeps

import (
	_ "github.com/bacanoo-io/norca/rigger"
	_ "github.com/bacanoo-io/norca/rigger/cli/norcaapi"
	_ "github.com/bacanoo-io/norca/rigger/fedpackage"
	_ "github.com/bacanoo-io/norca/rigger/sign"
)
