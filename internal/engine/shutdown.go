// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"regexp"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The stop of the agent. A client with drain_on_shutdown drains its node on
// a graceful leave, which the agent does on SIGINT with leave_on_interrupt.
// The generator writes leave_on_interrupt (only it, not
// leave_on_terminate), so a stop with SIGINT drains: a reboot, systemctl
// stop, rc-service norca stop. The restarts of the deployer stop the agent
// with SIGTERM (service.NoDrainFlag) and do not drain. The stop timeout of
// the service covers the drain.

// leaveOnInterruptLine is the top-level line of norca.hcl that makes a stop
// with SIGINT a graceful leave.
const leaveOnInterruptLine = "leave_on_interrupt = true"

// leaveOnInterruptRe finds leave_on_interrupt = true at the top level of a
// norca.hcl: the generator writes the attributes of the top level without
// indentation, and those of the blocks indented.
var leaveOnInterruptRe = regexp.MustCompile(`(?m)^leave_on_interrupt[ \t]*=[ \t]*true[ \t]*\r?$`)

// hasLeaveOnInterrupt reports whether the norca.hcl sets leave_on_interrupt
// at the top level, so that it is not written twice (a duplicate attribute
// would stop the agent from starting).
func hasLeaveOnInterrupt(hcl []byte) bool { return leaveOnInterruptRe.Match(hcl) }

// drainsOnShutdown reports whether the agent of node drains its node when it
// is stopped: a client of Linux with drain_on_shutdown. A master never does:
// leave_on_interrupt would make its server leave Raft on every stop, and
// validate refuses the block there. A Windows service has a single stop,
// which reaches the agent as an interrupt, so an apply restart would drain
// the node too: there the block is written without leave_on_interrupt, as
// before, and validate warns.
func drainsOnShutdown(node *config.NodeConfig, isMaster bool) bool {
	return !isMaster && !isWindowsNode(node) && node.ClientSettings != nil && node.ClientSettings.DrainOnShutdown != nil
}

// isWindowsNode reports whether the node runs Windows.
func isWindowsNode(node *config.NodeConfig) bool { return strings.EqualFold(node.Platform, "windows") }

const (
	// drainStopMargin is the stop timeout on top of the time of a drain on
	// shutdown: the agent itself waits the deadline, 5 seconds for the
	// servers to record its end and 5 for the leave, then shuts down.
	drainStopMargin = 2 * time.Minute

	// defaultMaxKillTimeout is the max_kill_timeout of the agent when the
	// client settings set none.
	defaultMaxKillTimeout = 30 * time.Second

	// workerShutdownMargin is the stop timeout of a server on top of its
	// worker_shutdown_timeout, for the rest of its shutdown.
	workerShutdownMargin = time.Minute
)

// agentUnit is the service of the agent of node. Its stop timeout covers the
// drain on shutdown of a client: the deadline and drainStopMargin; a forced
// drain stops the allocations at once, which takes up to their kill
// timeout; a drain with deadline "0" has no limit. Every other agent gets
// service.DefaultStopTimeout, a server at least its worker_shutdown_timeout
// and workerShutdownMargin.
func agentUnit(plan *config.DeploymentPlan, node *config.NodeConfig, isMaster bool) service.Unit {
	unit := service.Unit{FDLimit: plan.Tuning.FileDescriptorLimit, StopTimeout: service.DefaultStopTimeout}
	if drainsOnShutdown(node, isMaster) {
		d := node.ClientSettings.DrainOnShutdown
		deadline := time.Hour // the default of the agent
		if d.Deadline != "" {
			// validate refuses a deadline that is no duration.
			deadline, _ = time.ParseDuration(d.Deadline)
		}
		switch {
		case d.Force || deadline < 0:
			cs := *node.ClientSettings
			cs.MaxKillTimeout = plan.MaxKillTimeout(node, isMaster)
			unit.StopTimeout = drainStopMargin + clientMaxKillTimeout(&cs)
		case deadline == 0:
			unit.NoStopTimeout = true
		default:
			unit.StopTimeout = deadline + drainStopMargin
		}
	}
	if isMaster && node.ServerSettings != nil && node.ServerSettings.WorkerShutdownTimeout != "" {
		w, err := time.ParseDuration(node.ServerSettings.WorkerShutdownTimeout)
		if err == nil && w+workerShutdownMargin > unit.StopTimeout {
			unit.StopTimeout = w + workerShutdownMargin
		}
	}
	return unit
}

// clientMaxKillTimeout is the max_kill_timeout of the client settings: their
// max_kill_timeout, or else a literal duration in their extra (validate
// refuses both at once). Without one it is the agent's default; a negative
// one counts as the default too, which only makes the stop timeout longer.
func clientMaxKillTimeout(cs *config.ClientSettings) time.Duration {
	if cs == nil {
		return defaultMaxKillTimeout
	}
	if cs.MaxKillTimeout != "" {
		// validate refuses a max_kill_timeout that is no duration.
		d, err := time.ParseDuration(cs.MaxKillTimeout)
		if err != nil || d < 0 {
			return defaultMaxKillTimeout
		}
		return d
	}
	if cs.Extra == "" {
		return defaultMaxKillTimeout
	}
	file, diags := hclsyntax.ParseConfig([]byte(cs.Extra), "extra", hcl.InitialPos)
	if diags.HasErrors() {
		return defaultMaxKillTimeout
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return defaultMaxKillTimeout
	}
	attr, ok := body.Attributes["max_kill_timeout"]
	if !ok {
		return defaultMaxKillTimeout
	}
	v, diags := attr.Expr.Value(nil)
	if diags.HasErrors() || v.IsNull() || !v.IsKnown() || v.Type() != cty.String {
		return defaultMaxKillTimeout
	}
	d, err := time.ParseDuration(v.AsString())
	if err != nil || d < 0 {
		return defaultMaxKillTimeout
	}
	return d
}
