// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Command norca-gitops is the GitOps controller of norca-deployer run in the
// cluster: the operator of the gitops.norca.io/Binding objects (package
// operator). It runs, polls and heals each Binding as the GitOps daemon runs
// its bindings, with the tokens the Binding names.
//
//	norca-gitops [flags]
//
// The Norca API is read from the environment (NORCA_ADDR, NORCA_TOKEN); as a
// job, NORCA_ADDR=unix://${NORCA_SECRETS_DIR}/api.sock with the workload
// identity.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/bacanoo-io/norca-deployer/internal/operator"
)

// version is set at build time (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := operator.Run(ctx, os.Args[1:], version); err != nil {
		fmt.Fprintln(os.Stderr, "norca-gitops:", err)
		os.Exit(1)
	}
}
