// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestRun_CommandLine(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		args     []string
		wantCode int
		wantErr  string
	}{
		{name: "no command", args: nil, wantCode: exitUsage, wantErr: "Usage:"},
		{name: "unknown command", args: []string{"push"}, wantCode: exitUsage, wantErr: `unknown command "push"`},
		{name: "version", args: []string{"version"}, wantCode: 0},
		{name: "help", args: []string{"help"}, wantCode: 0},
		{name: "publish without a directory", args: []string{"publish", "-key", "k.pem"}, wantCode: exitUsage, wantErr: "got 0 arguments"},
		{name: "publish with two directories", args: []string{"publish", "a", "b", "-key", "k.pem"}, wantCode: exitUsage, wantErr: "got 2 arguments"},
		{name: "publish without a key", args: []string{"publish", "stack"}, wantCode: exitUsage, wantErr: "needs -key"},
		{name: "publish with an unknown flag", args: []string{"publish", "stack", "-sign"}, wantCode: exitUsage, wantErr: "-sign"},
		{name: "publish -h", args: []string{"publish", "-h"}, wantCode: 0},
		{name: "publish with a missing key file", args: []string{"publish", "stack", "-key", "no-such-key.pem"}, wantCode: exitFailure, wantErr: "the signing key"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var stderr bytes.Buffer

			code := run(t.Context(), tt.args, io.Discard, &stderr)
			if code != tt.wantCode {
				t.Errorf("exit code %d, want %d (stderr %q)", code, tt.wantCode, stderr.String())
			}

			if !strings.Contains(stderr.String(), tt.wantErr) {
				t.Errorf("stderr %q, want it to contain %q", stderr.String(), tt.wantErr)
			}
		})
	}
}

func TestParsePublish(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
		want publishFlags
	}{
		{
			name: "flags after the directory",
			args: []string{"stack", "-key", "k.pem", "-message", "first", "-allowed-kind", "DNSRecord", "-allowed-kind", "Zone", "-vendor-out", "out"},
			want: publishFlags{dir: "stack", key: "k.pem", message: "first", allowedKinds: []string{"DNSRecord", "Zone"}, vendorOut: "out"},
		},
		{
			name: "flags before and after the directory",
			args: []string{"-key", "k.pem", "stack", "-message", "first"},
			want: publishFlags{dir: "stack", key: "k.pem", message: "first"},
		},
		{
			name: "a directory after --",
			args: []string{"-key", "k.pem", "--", "-stack"},
			want: publishFlags{dir: "-stack", key: "k.pem"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parsePublish(tt.args, io.Discard)
			if err != nil {
				t.Fatalf("parsePublish: %v", err)
			}

			if got.dir != tt.want.dir || got.key != tt.want.key || got.message != tt.want.message ||
				got.vendorOut != tt.want.vendorOut || !slices.Equal(got.allowedKinds, tt.want.allowedKinds) {
				t.Errorf("parsePublish = %+v, want %+v", *got, tt.want)
			}
		})
	}
}
