// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"errors"
	"strings"
	"testing"
)

func TestLocalRegion(t *testing.T) {
	boom := errors.New("Unexpected response code: 500")

	tests := []struct {
		name    string
		env     string
		agent   func() (string, error)
		want    string
		wantErr string
	}{
		{name: "env wins, the agent is not asked", env: "eu-1", agent: func() (string, error) { t.Error("agent asked"); return "x", nil }, want: "eu-1"},
		{name: "env unset, agent answers", agent: func() (string, error) { return "eu-2", nil }, want: "eu-2"},
		{name: "env unset, agent fails", agent: func() (string, error) { return "", boom }, wantErr: "NORCA_REGION is not set"},
		{name: "both empty", agent: func() (string, error) { return "", nil }, wantErr: "region of the local agent is unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := localRegion(tt.env, tt.agent)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}

				return
			}

			if err != nil || got != tt.want {
				t.Fatalf("region = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}
