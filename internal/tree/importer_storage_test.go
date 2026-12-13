// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// storageAPI is a cluster with two CSI volumes (one of them a release
// owns), a volume of a namespace that is no directory name, and the
// scheduler and autopilot configuration of the region. Norca never returns
// the secrets of a volume; the volume data has some all the same, so that
// the test sees that the import writes none even if a server did.
func storageAPI() statusAPI {
	return statusAPI{
		"/v1/releases": `[{"Status":{"resources":[{"type":"volume","namespace":"shop","name":"owned"}]}}]`,
		"/v1/volumes":  `[{"ID":"data","Namespace":"shop"},{"ID":"owned","Namespace":"shop"},{"ID":"x","Namespace":"Bad_NS"}]`,
		"/v1/volume/csi/data": `{"ID":"data","Name":"Shop data","Namespace":"shop","ExternalID":"vol-0abc","PluginID":"ebs",` +
			`"RequestedCapacityMin":10737418240,"RequestedCapacityMax":0,` +
			`"RequestedCapabilities":[{"AccessMode":"single-node-writer","AttachmentMode":"file-system"}],` +
			`"MountOptions":{"FSType":"ext4","MountFlags":["noatime"]},` +
			`"Secrets":{"token":"top-s3cret"},"Parameters":{"type":"gp3"},"Context":{"zone":"a"},` +
			`"RequestedTopologies":{"Required":[{"Segments":{"zone":"eu-1a"}}]},"Schedulable":true,"CreateIndex":9}`,
		"/v1/operator/scheduler/configuration": `{"SchedulerConfig":{"SchedulerAlgorithm":"spread","MemoryOversubscriptionEnabled":true,` +
			`"RejectJobRegistration":false,"PauseEvalBroker":false,"PreemptionConfig":{"SystemSchedulerEnabled":true,` +
			`"SysBatchSchedulerEnabled":false,"BatchSchedulerEnabled":false,"ServiceSchedulerEnabled":true},"CreateIndex":5}}`,
		"/v1/operator/autopilot/configuration": `{"CleanupDeadServers":true,"LastContactThreshold":200000000,"MaxTrailingLogs":250,` +
			`"MinQuorum":0,"ServerStabilizationTime":"10s","EnableRedundancyZones":false,"TargetVoters":3,` +
			`"StandbyFailoverAfter":60000000000,"StandbyCooldown":0,"ModifyIndex":4}`,
	}
}

// CSI volumes are imported as Rigger reads them, never with the values of
// their secrets; the scheduler and autopilot configuration only when asked
// for, with every field.
func TestImporter_StorageKinds(t *testing.T) {
	t.Parallel()

	im := &Importer{Client: storageAPI(), Region: "eu-1", Kinds: map[string]bool{
		KindVolume: true, KindSchedulerConfig: true, KindAutopilotConfig: true,
	}}

	out, err := im.Import(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	for name, data := range out.Files {
		if strings.Contains(string(data), "top-s3cret") {
			t.Fatalf("%s holds the secret of the volume:\n%s", name, data)
		}
	}

	vol := squash(string(out.Files["namespaces/shop/volumes/data.volume.hcl"]))
	for _, want := range []string{
		`volume "data" {`, `id = "data"`, `name = "Shop data"`, `type = "csi"`, `plugin_id = "ebs"`, `external_id = "vol-0abc"`,
		`capacity_min = "10GiB"`, `capability { access_mode = "single-node-writer" attachment_mode = "file-system" }`,
		`mount_options { fs_type = "ext4" mount_flags = ["noatime"] }`,
		`parameters = { type = "gp3" }`, `context = { zone = "a" }`,
		`topology_request { required { topology { segments = { zone = "eu-1a" } } } }`,
	} {
		if !strings.Contains(vol, want) {
			t.Errorf("data.volume.hcl has no %q:\n%s", want, vol)
		}
	}

	if strings.Contains(vol, "capacity_max") || strings.Contains(vol, "Schedulable") || strings.Contains(vol, "secrets") {
		t.Errorf("data.volume.hcl holds a field of the servers or a zero:\n%s", vol)
	}

	if out.Files["namespaces/shop/volumes/owned.volume.hcl"] != nil {
		t.Error("the volume a release owns is written")
	}

	sched := squash(string(out.Files["global/operator/default.scheduler.hcl"]))
	for _, want := range []string{
		`scheduler_config {`, `scheduler_algorithm = "spread"`, `memory_oversubscription_enabled = true`,
		`preemption_config { system_scheduler_enabled = true sysbatch_scheduler_enabled = false batch_scheduler_enabled = false service_scheduler_enabled = true }`,
	} {
		if !strings.Contains(sched, want) {
			t.Errorf("default.scheduler.hcl has no %q:\n%s", want, sched)
		}
	}

	// The two switches of an operator are never written: a block that names
	// one is refused in a package of the federation, and a release owns
	// only what its block sets, so they stay as they are.
	for _, name := range []string{"reject_job_registration", "pause_eval_broker"} {
		if strings.Contains(sched, name) {
			t.Errorf("default.scheduler.hcl names the switch %s:\n%s", name, sched)
		}
	}

	if warned := strings.Join(out.Warnings, "\n"); strings.Contains(warned, "reject_job_registration") || strings.Contains(warned, "pause_eval_broker") {
		t.Errorf("a warning names a switch that is off: %v", out.Warnings)
	}

	auto := squash(string(out.Files["global/operator/default.autopilot.hcl"]))
	for _, want := range []string{
		`autopilot_config {`, `cleanup_dead_servers = true`, `last_contact_threshold = "200ms"`, `max_trailing_logs = 250`,
		`min_quorum = 0`, `server_stabilization_time = "10s"`, `target_voters = 3`, `standby_failover_after = "1m0s"`,
		`standby_cooldown = "0s"`,
	} {
		if !strings.Contains(auto, want) {
			t.Errorf("default.autopilot.hcl has no %q:\n%s", want, auto)
		}
	}

	if strings.Contains(auto, "redundancy") {
		t.Errorf("default.autopilot.hcl holds an option Norca refuses:\n%s", auto)
	}

	joined := strings.Join(out.Skipped, "\n")
	if !strings.Contains(joined, "volume shop/owned: a release owns it") || !strings.Contains(joined, "volume Bad_NS/x") {
		t.Errorf("skipped %v", out.Skipped)
	}

	if !slices.ContainsFunc(out.Warnings, func(w string) bool {
		return strings.Contains(w, "volume shop/data is written without secrets") && strings.Contains(w, `"!env:NORCA_VOLUME_SHOP_DATA_<KEY>"`)
	}) {
		t.Errorf("warnings %v", out.Warnings)
	}

	fsys := fstest.MapFS{"workbook.hcl": {Data: []byte(goodManifest)}}
	for p, data := range out.Files {
		fsys[p] = &fstest.MapFile{Data: data}
	}

	if _, err := Load(fsys); err != nil {
		t.Fatalf("the imported workbook does not load: %v", err)
	}
}

// Volumes are imported by default; the operator configurations only when
// asked for: a file of them makes the workbook own every field it sets.
func TestImporter_StorageDefaults(t *testing.T) {
	t.Parallel()

	if !slices.Contains(importKinds, KindVolume) {
		t.Error("volumes are not imported by default")
	}

	if slices.Contains(importKinds, KindSchedulerConfig) || slices.Contains(importKinds, KindAutopilotConfig) {
		t.Error("an operator configuration is imported by default")
	}

	out, err := (&Importer{Client: storageAPI(), Region: "eu-1"}).Import(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if out.Files["global/operator/default.scheduler.hcl"] != nil || out.Files["namespaces/shop/volumes/data.volume.hcl"] == nil {
		t.Fatalf("files %v", keys(out.Files))
	}
}

func TestVolumeSecretEnvPrefix(t *testing.T) {
	t.Parallel()

	if got := volumeSecretEnvPrefix("shop", "pg-data.1"); got != "NORCA_VOLUME_SHOP_PG_DATA_1_" {
		t.Errorf("volumeSecretEnvPrefix = %q", got)
	}
}

func TestByteSizeText(t *testing.T) {
	t.Parallel()

	for in, want := range map[int64]string{10737418240: "10GiB", 1048576: "1MiB", 1536: "1536", 3 << 40: "3TiB"} {
		if got := byteSizeText(in); got != want {
			t.Errorf("byteSizeText(%d) = %q, want %q", in, got, want)
		}
	}
}

// A switch that is on is left out as one that is off, and the import says
// so: the file would set it for good, and a package that names it is
// refused.
func TestImporter_SchedulerSwitchesOn(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		reject, pause bool
		want          []string
	}{
		"reject_job_registration": {reject: true, want: []string{"reject_job_registration"}},
		"pause_eval_broker":       {pause: true, want: []string{"pause_eval_broker"}},
		"both":                    {reject: true, pause: true, want: []string{"reject_job_registration", "pause_eval_broker"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			api := statusAPI{
				"/v1/releases": `[]`,
				"/v1/operator/scheduler/configuration": fmt.Sprintf(`{"SchedulerConfig":{"SchedulerAlgorithm":"binpack",`+
					`"RejectJobRegistration":%v,"PauseEvalBroker":%v,"PreemptionConfig":{}}}`, tc.reject, tc.pause),
			}
			im := &Importer{Client: api, Region: "eu-1", Kinds: map[string]bool{KindSchedulerConfig: true}}

			out, err := im.Import(context.Background())
			if err != nil {
				t.Fatal(err)
			}

			sched := string(out.Files["global/operator/default.scheduler.hcl"])
			if !strings.Contains(sched, "scheduler_algorithm") || strings.Contains(sched, "reject_job_registration") || strings.Contains(sched, "pause_eval_broker") {
				t.Errorf("default.scheduler.hcl:\n%s\nwant the block without the switches", sched)
			}

			warned := strings.Join(out.Warnings, "\n")
			for _, sw := range []string{"reject_job_registration", "pause_eval_broker"} {
				if strings.Contains(warned, sw+" = true") != slices.Contains(tc.want, sw) {
					t.Errorf("warnings %q; want a warning of exactly %v", out.Warnings, tc.want)
				}
			}
		})
	}
}
