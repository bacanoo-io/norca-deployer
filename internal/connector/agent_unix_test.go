// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package connector

import (
	"strings"
	"testing"
	"time"
)

func TestDialAgent_NoVariable(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	if _, err := (Login{User: "deploy", Agent: true}).Check(t.Context(), time.Now()); err == nil || !strings.Contains(err.Error(), "SSH_AUTH_SOCK is not set") {
		t.Errorf("got %v", err)
	}
}
