// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

// The zones of a change window (policy.window) are read from the embedded
// IANA database: a host without one (Windows, a minimal container) knows
// them too.
import _ "time/tzdata"
