// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
)

// The import of CSI volumes and of the scheduler and autopilot
// configuration, in the formats Rigger reads them in: a volume block that
// holds what norca volume register reads, and the blocks scheduler_config
// and autopilot_config with the fields of the operator API in snake case.

// apiVolume is a CSI volume as the API writes it.
type apiVolume struct {
	ID, Name, Namespace, ExternalID, PluginID, CloneID, SnapshotID string
	RequestedCapacityMin, RequestedCapacityMax                     int64
	RequestedCapabilities                                          []struct{ AccessMode, AttachmentMode string }
	MountOptions                                                   *struct {
		FSType     string
		MountFlags []string
	}
	Parameters, Context map[string]string
	RequestedTopologies *struct {
		Required, Preferred []struct{ Segments map[string]string }
	}
}

// volumeSecretEnvPrefix is how the environment variables the import
// suggests for the secrets of a volume begin (NORCA_VOLUME_<NAMESPACE>_<ID>_,
// the key follows).
func volumeSecretEnvPrefix(namespace, id string) string {
	return "NORCA_VOLUME_" + envPart(namespace) + "_" + envPart(id) + "_"
}

// envPart is s in upper case with every character an environment variable
// name can't hold made "_", without "_" at its ends.
func envPart(s string) string {
	return strings.Trim(envUnsafe.ReplaceAllString(strings.ToUpper(s), "_"), "_")
}

// byteSizeText writes a number of bytes as a size norca volume register
// reads: with the largest binary unit that divides it, else the number.
func byteSizeText(n int64) string {
	for _, u := range []struct {
		unit string
		size int64
	}{{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}} {
		if n >= u.size && n%u.size == 0 {
			return strconv.FormatInt(n/u.size, 10) + u.unit
		}
	}

	return strconv.FormatInt(n, 10)
}

func (im *Importer) volumes(ctx context.Context, out *Imported, owned map[string]bool) error {
	var list []struct{ ID, Namespace string }
	if err := getJSON(ctx, im.Client, "/v1/volumes?"+im.query("type", "csi", "namespace", "*"), &list); err != nil {
		return err
	}

	slices.SortFunc(list, func(a, b struct{ ID, Namespace string }) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.ID, b.ID))
	})

	used := map[string]usedLabels{}

	for _, stub := range list {
		ns := stub.Namespace

		switch {
		case owned[KindVolume+"/"+ns+"/"+stub.ID]:
			out.skip("volume %s/%s: a release owns it", ns, stub.ID)

			continue
		case !namespaceName.MatchString(ns):
			out.skip("volume %s/%s: the namespace is no name of a namespace directory", ns, stub.ID)

			continue
		}

		if used[ns] == nil {
			used[ns] = usedLabels{}
		}

		label := used[ns].label(stub.ID)
		if label == "" {
			out.skip("volume %s/%s: the ID gives no name of a resource file: write it by hand", ns, stub.ID)

			continue
		}

		var v apiVolume
		if err := getJSON(ctx, im.Client, "/v1/volume/csi/"+url.PathEscape(stub.ID)+"?"+im.query("namespace", ns), &v); err != nil {
			return err
		}

		out.Files["namespaces/"+ns+"/volumes/"+label+".volume.hcl"] = im.renderVolume(out, label, &v)
	}

	return nil
}

// renderVolume writes a volume without secrets: the servers never return
// them (GET /v1/volume/csi/:id has none), so the import cannot know
// whether the volume has any. A warning says how to add them; until then
// the servers keep the ones the volume has, since a release that sends a
// volume without secrets leaves them as they are.
func (im *Importer) renderVolume(out *Imported, label string, v *apiVolume) []byte {
	f := hclwrite.NewEmptyFile()
	body := f.Body().AppendNewBlock("volume", []string{label}).Body()

	setString(body, "id", v.ID)
	setString(body, "name", v.Name)
	setString(body, "type", "csi")
	setString(body, "plugin_id", v.PluginID)
	setString(body, "external_id", v.ExternalID)
	setString(body, "clone_id", v.CloneID)
	setString(body, "snapshot_id", v.SnapshotID)

	if v.RequestedCapacityMin > 0 {
		setString(body, "capacity_min", byteSizeText(v.RequestedCapacityMin))
	}

	if v.RequestedCapacityMax > 0 {
		setString(body, "capacity_max", byteSizeText(v.RequestedCapacityMax))
	}

	for _, c := range v.RequestedCapabilities {
		cb := body.AppendNewBlock("capability", nil).Body()
		setString(cb, "access_mode", c.AccessMode)
		setString(cb, "attachment_mode", c.AttachmentMode)
	}

	if m := v.MountOptions; m != nil && (m.FSType != "" || len(m.MountFlags) > 0) {
		mb := body.AppendNewBlock("mount_options", nil).Body()
		setString(mb, "fs_type", m.FSType)

		if len(m.MountFlags) > 0 {
			mb.SetAttributeValue("mount_flags", stringList(m.MountFlags))
		}
	}

	out.Warnings = append(out.Warnings, fmt.Sprintf("the volume %s/%s is written without secrets: the servers never return the "+
		"secrets of a volume, and they keep the ones it has. If it has secrets the workbook should own, add a secrets block "+
		"whose values read environment variables (<key> = \"!env:%s<KEY>\"), set them where the deployer runs and allow them "+
		"in values.env of the startup configuration (norca-workbook.hcl)", v.Namespace, v.ID, volumeSecretEnvPrefix(v.Namespace, v.ID)))

	if len(v.Parameters) > 0 {
		body.SetAttributeValue("parameters", stringMap(v.Parameters))
	}

	if len(v.Context) > 0 {
		body.SetAttributeValue("context", stringMap(v.Context))
	}

	if t := v.RequestedTopologies; t != nil && (len(t.Required) > 0 || len(t.Preferred) > 0) {
		tb := body.AppendNewBlock("topology_request", nil).Body()

		for _, part := range []struct {
			name string
			list []struct{ Segments map[string]string }
		}{{"required", t.Required}, {"preferred", t.Preferred}} {
			if len(part.list) == 0 {
				continue
			}

			pb := tb.AppendNewBlock(part.name, nil).Body()
			for _, topo := range part.list {
				pb.AppendNewBlock("topology", nil).Body().SetAttributeValue("segments", stringMap(topo.Segments))
			}
		}
	}

	return hclwrite.Format(f.Bytes())
}

// operatorConfigName is the name the servers give the scheduler and the
// autopilot configuration of a region in a release.
const operatorConfigName = "region"

func (im *Importer) schedulerConfig(ctx context.Context, out *Imported, owned map[string]bool) error {
	if owned[KindSchedulerConfig+"//"+operatorConfigName] {
		out.skip("scheduler-config: a release owns it")

		return nil
	}

	var resp struct {
		SchedulerConfig *struct {
			SchedulerAlgorithm                                   string
			MemoryOversubscriptionEnabled, RejectJobRegistration bool
			PauseEvalBroker                                      bool
			PreemptionConfig                                     struct {
				SystemSchedulerEnabled, SysBatchSchedulerEnabled bool
				BatchSchedulerEnabled, ServiceSchedulerEnabled   bool
			}
		}
	}

	if err := getJSON(ctx, im.Client, "/v1/operator/scheduler/configuration?"+im.query(), &resp); err != nil {
		return err
	}

	c := resp.SchedulerConfig
	if c == nil {
		out.skip("scheduler-config: the servers have none")

		return nil
	}

	f := hclwrite.NewEmptyFile()
	body := f.Body().AppendNewBlock("scheduler_config", nil).Body()
	setString(body, "scheduler_algorithm", c.SchedulerAlgorithm)
	body.SetAttributeValue("memory_oversubscription_enabled", cty.BoolVal(c.MemoryOversubscriptionEnabled))

	// The two switches of an operator are never written, on or off: a
	// release owns only the fields its block sets, so they stay as they
	// are, and a block that names one cannot go into a configuration
	// package of a federation, which the servers and publish refuse. One
	// that is on is said, as the file does not keep it.
	for _, sw := range []struct {
		name string
		on   bool
	}{{"reject_job_registration", c.RejectJobRegistration}, {"pause_eval_broker", c.PauseEvalBroker}} {
		if sw.on {
			out.Warnings = append(out.Warnings, fmt.Sprintf("the scheduler configuration has %s = true, which is not written: "+
				"it is a switch an operator sets by hand (norca operator scheduler set-config), the file leaves it as it is, "+
				"and a configuration package of a federation that names it is refused", sw.name))
		}
	}

	pb := body.AppendNewBlock("preemption_config", nil).Body()
	p := c.PreemptionConfig
	pb.SetAttributeValue("system_scheduler_enabled", cty.BoolVal(p.SystemSchedulerEnabled))
	pb.SetAttributeValue("sysbatch_scheduler_enabled", cty.BoolVal(p.SysBatchSchedulerEnabled))
	pb.SetAttributeValue("batch_scheduler_enabled", cty.BoolVal(p.BatchSchedulerEnabled))
	pb.SetAttributeValue("service_scheduler_enabled", cty.BoolVal(p.ServiceSchedulerEnabled))

	out.Files["global/operator/default.scheduler.hcl"] = hclwrite.Format(f.Bytes())

	return nil
}

func (im *Importer) autopilotConfig(ctx context.Context, out *Imported, owned map[string]bool) error {
	if owned[KindAutopilotConfig+"//"+operatorConfigName] {
		out.skip("autopilot-config: a release owns it")

		return nil
	}

	var c struct {
		CleanupDeadServers                            bool
		LastContactThreshold, ServerStabilizationTime apiDuration
		StandbyFailoverAfter, StandbyCooldown         apiDuration
		MaxTrailingLogs                               uint64
		MinQuorum, TargetVoters                       uint
	}

	if err := getJSON(ctx, im.Client, "/v1/operator/autopilot/configuration?"+im.query(), &c); err != nil {
		return err
	}

	duration := func(d apiDuration) cty.Value {
		if d == "" {
			return cty.StringVal("0s")
		}

		return cty.StringVal(string(d))
	}

	// The options Norca's autopilot refuses (redundancy zones, upgrade
	// migrations) are left out: they are off, and a file may not set them.
	f := hclwrite.NewEmptyFile()
	body := f.Body().AppendNewBlock("autopilot_config", nil).Body()
	body.SetAttributeValue("cleanup_dead_servers", cty.BoolVal(c.CleanupDeadServers))
	body.SetAttributeValue("last_contact_threshold", duration(c.LastContactThreshold))
	body.SetAttributeValue("max_trailing_logs", cty.NumberUIntVal(c.MaxTrailingLogs))
	body.SetAttributeValue("min_quorum", cty.NumberUIntVal(uint64(c.MinQuorum)))
	body.SetAttributeValue("server_stabilization_time", duration(c.ServerStabilizationTime))
	body.SetAttributeValue("target_voters", cty.NumberUIntVal(uint64(c.TargetVoters)))
	body.SetAttributeValue("standby_failover_after", duration(c.StandbyFailoverAfter))
	body.SetAttributeValue("standby_cooldown", duration(c.StandbyCooldown))

	out.Files["global/operator/default.autopilot.hcl"] = hclwrite.Format(f.Bytes())

	return nil
}
