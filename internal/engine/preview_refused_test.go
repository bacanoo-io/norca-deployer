// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// linkAnswer is what the servers say of a link CA with the root of a fingerprint.
func linkAnswer(fingerprint string) string {
	data, _ := json.Marshal(map[string]any{"TrustDomain": "eu.link", "Installed": true, "RootFingerprint": fingerprint,
		"NotBefore": time.Now().Add(-time.Hour), "NotAfter": time.Now().AddDate(1, 0, 0)})
	return answer200 + string(data)
}

// The link CA as an apply finds it on each run, whatever is due: it reads the key of
// the root first.
func TestPreviewCluster_LinkRootKey(t *testing.T) {
	const stops = "refused link CA: an apply stops here: "
	auto := strings.Replace(bootstrapPlan, "security:\n", "security:\n  region_links: {ca: AUTO_GENERATE, ca_dir: link-ca}\n", 1)
	own := strings.Replace(bootstrapPlan, "security:\n", "security:\n  region_links: {ca: \"link-ca/"+config.LinkRootCertFile+",link-ca/"+config.LinkRootKeyFile+"\"}\n", 1)
	keyFile := func(r *Runner) string { return filepath.Join(r.plan.BaseDir(), "link-ca", config.LinkRootKeyFile) }
	damage := func(t *testing.T, r *Runner) {
		t.Helper()
		writeFiles(t, r.plan.BaseDir(), map[string]string{"link-ca/" + config.LinkRootKeyFile: "no key"})
	}
	encrypt := func(t *testing.T, r *Runner) {
		t.Helper()
		enc, err := testVault(t).Encrypt(string(readBytes(t, keyFile(r))))
		if err != nil {
			t.Fatal(err)
		}
		writeFiles(t, r.plan.BaseDir(), map[string]string{"link-ca/" + config.LinkRootKeyFile: enc})
	}
	for _, tt := range []struct {
		name, plan string
		began      time.Duration // the age of the root
		set        func(*testing.T, *Runner)
		want, warn string
	}{
		{"a key in the clear", auto, 0, func(*testing.T, *Runner) {}, "", "The link root key is stored UNENCRYPTED in "},
		{"that an apply encrypts", auto, 0, func(t *testing.T, r *Runner) { t.Helper(); r.vault = testVault(t) },
			"update link CA: the key of the link root on this machine is encrypted with the master key, which every plan that shares it needs then", ""},
		{"damaged", auto, 0, damage, stops + "the link root key ", ""},
		{"damaged, of the user", own, 0, damage, stops + "the link root key ", ""},
		{"without its master key", auto, 0, encrypt, stops + "the link root key ", ""},
		{"with another master key", auto, 0, func(t *testing.T, r *Runner) { t.Helper(); encrypt(t, r); r.vault = testVault(t) }, stops + "the link root key ", ""},
		{"gone", auto, 0, func(t *testing.T, r *Runner) {
			t.Helper()
			if err := os.Remove(keyFile(r)); err != nil {
				t.Fatal(err)
			}
		}, stops + "the link root ", ""},
		{"a root of the user that ends", own, 9 * 365 * 24 * time.Hour, func(*testing.T, *Runner) {}, "", "The link root "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, first, api := bootstrapRunner(t, tt.plan)
			api.answers["GET "+linkCAStatusPath] = linkAnswer(writeRoot(t, filepath.Join(r.plan.BaseDir(), "link-ca"), time.Now().Add(-tt.began)))
			tt.set(t, r)
			got := strings.Join(previewFirst(t, r, first, api, "link CA"), "\n")
			if !strings.HasPrefix(got, tt.want) || tt.want == "" && got != "" {
				t.Errorf("got %q, want %q", got, tt.want)
			}
			if warn := strings.Join(r.Notes().Warnings, "\n"); !strings.HasPrefix(warn, tt.warn) || tt.warn == "" && warn != "" {
				t.Errorf("warnings %q, want %q", warn, tt.warn)
			}
		})
	}
	t.Run("the region uses another root", func(t *testing.T) {
		r, first, api := bootstrapRunner(t, auto)
		writeRoot(t, filepath.Join(r.plan.BaseDir(), "link-ca"), time.Now())
		api.answers["GET "+linkCAStatusPath] = linkAnswer(strings.Repeat("ab", 32))
		got := previewFirst(t, r, first, api, "link CA")
		if len(got) != 1 || !strings.HasPrefix(got[0], stops+`region "eu" uses the link root with SHA-256 fingerprint `) {
			t.Errorf("got %q", got)
		}
	})
}

// An apply with a master key encrypts both keys of ca_dir.
func TestPreviewCluster_NextLinkRootKey(t *testing.T) {
	r, first, api := bootstrapRunner(t, strings.Replace(bootstrapPlan, "security:\n", "security:\n  region_links: {ca: AUTO_GENERATE, ca_dir: link-ca}\n", 1))
	root := writeRoot(t, filepath.Join(r.plan.BaseDir(), "link-ca"), time.Now())
	next, err := RotateLinkRoot(r.plan, nil, false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	api.answers["GET "+linkCAStatusPath] = strings.Replace(linkAnswer(root), "{", `{"NextRootFingerprint":"`+next.Fingerprint+`",`, 1)
	r.vault = testVault(t)
	got := previewFirst(t, r, first, api, "link CA")
	const encrypted = " on this machine is encrypted with the master key, which every plan that shares it needs then"
	want := []string{"update link CA: the key of the link root" + encrypted, "update link CA: the key of the next link root" + encrypted}
	if !slices.Equal(got, want) || len(r.Notes().Warnings) != 0 {
		t.Errorf("got %q, warnings %q", got, r.Notes().Warnings)
	}
}

// The rotation of the link root: each step that an apply does is there, and the plan
// does none, also not the end of one that a run began.
func TestPreviewCluster_LinkRotation(t *testing.T) {
	plan := strings.Replace(bootstrapPlan, "security:\n", "security:\n  region_links: {ca: AUTO_GENERATE, ca_dir: link-ca}\n", 1)
	due := func(_, next string) linkRotation {
		return linkRotation{NextFingerprint: next, PreparedAt: time.Now().Add(-2 * time.Hour), ActivateAt: time.Now().Add(-time.Hour)}
	}
	for _, tt := range []struct {
		name    string
		rot     func(root, next string) linkRotation
		want    []string
		damaged string // a file
	}{
		{"a next root that is due", due, []string{"update link CA: the next link root NEXT becomes the root"}, ""},
		{"whose key replaces a damaged one", due, []string{"update link CA: the next link root NEXT becomes the root"}, config.LinkRootKeyFile},
		{"whose key is damaged", due, []string{"refused link CA: an apply stops here: the link root key DIR" + config.LinkNextRootKeyFile +
			" is not the key of its certificate: tls: failed to find any PEM data in key input"}, config.LinkNextRootKeyFile},
		{"a next root that waits", func(_, next string) linkRotation {
			return linkRotation{NextFingerprint: next, PreparedAt: time.Now().Add(-2 * time.Hour), ActivateAt: time.Now().Add(time.Hour)}
		}, []string{"update link CA: the region must trust the next link root NEXT"}, ""},
		{"a next root that waits, and that the state calls replaced too", func(_, next string) linkRotation {
			return linkRotation{NextFingerprint: next, PreparedAt: time.Now().Add(-2 * time.Hour), ActivateAt: time.Now().Add(time.Hour), Replaced: []string{next}}
		}, []string{"update link CA: the region must trust the next link root NEXT"}, ""},
		{"a switch that stopped", func(root, _ string) linkRotation {
			return linkRotation{PreviousFingerprint: root, SwitchedAt: time.Now(), DropPreviousAt: time.Now().Add(time.Hour)}
		}, []string{"update link CA: the switch to the next link root, which an earlier run began, is finished"}, ""},
		{"a switch that stopped after the key", func(root, _ string) linkRotation {
			return linkRotation{PreviousFingerprint: root, SwitchedAt: time.Now(), DropPreviousAt: time.Now().Add(time.Hour)}
		}, []string{"update link CA: the switch to the next link root, which an earlier run began, is finished"}, ""},
		{"a replacement that stopped", func(_, next string) linkRotation {
			return linkRotation{Replaced: []string{"another root", next}}
		}, []string{"update link CA: the replacement of the link root, which an earlier run began, is finished"}, ""},
		{"a replacement that stopped, with a damaged key", func(_, next string) linkRotation {
			return linkRotation{Replaced: []string{"another root", next}}
		}, []string{"refused link CA: an apply stops here: the link root key DIR" + config.LinkRootKeyFile +
			" is not the key of its certificate: tls: failed to find any PEM data in key input"}, config.LinkRootKeyFile},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, first, api := bootstrapRunner(t, plan)
			dir := filepath.Join(r.plan.BaseDir(), "link-ca")
			next := writeRoot(t, dir, time.Now())
			for from, to := range map[string]string{config.LinkRootCertFile: config.LinkNextRootCertFile, config.LinkRootKeyFile: config.LinkNextRootKeyFile} {
				if err := os.Rename(filepath.Join(dir, from), filepath.Join(dir, to)); err != nil {
					t.Fatal(err)
				}
			}
			root := writeRoot(t, dir, time.Now())
			data, err := json.Marshal(tt.rot(root, next))
			if err != nil {
				t.Fatal(err)
			}
			writeFiles(t, dir, map[string]string{config.LinkRotationFile: string(data)})
			if tt.name == "a switch that stopped after the key" {
				if err := os.Rename(filepath.Join(dir, config.LinkNextRootKeyFile), filepath.Join(dir, config.LinkRootKeyFile)); err != nil {
					t.Fatal(err)
				}
			}
			api.answers["GET "+linkCAStatusPath] = linkAnswer(root)
			for i := range tt.want {
				tt.want[i] = strings.NewReplacer("NEXT", next, "DIR", dir+string(filepath.Separator)).Replace(tt.want[i])
			}
			if tt.damaged != "" {
				writeFiles(t, dir, map[string]string{tt.damaged: "no key"})
			}
			sameLines(t, previewFirst(t, r, first, api, "link CA"), tt.want)
		})
	}
}

// What an apply no longer does after it stopped says so, and what would be a refusal
// of an apply has its reason.
func TestPreviewCluster_Refused(t *testing.T) {
	const (
		after    = "; an apply stops before it, at ACL policy ops"
		platform = `{"Plan":{"stack":"platform","region":"eu","outputs":[],"releases":[`
	)
	removeRules := func(t *testing.T, c *readCluster) {
		t.Helper()
		if err := os.Remove(filepath.Join(c.plan.BaseDir(), "ops.hcl")); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name string
		set  func(*testing.T, *readCluster, *Runner)
		plan string // the answer to the plan of the stack
		want []string
	}{
		{"a policy without its file", func(t *testing.T, c *readCluster, r *Runner) {
			t.Helper()
			changePlan(t, c, "      - {name: ops, rules_file: ops.hcl}", "      - {name: ops, rules_file: ops.hcl}\n      - {name: dev, rules: 'node { policy = \"read\" }'}")
			removeRules(t, c)
		}, `{"release":{"namespace":"platform","name":"cache"},"action":"upgrade","module":{"name":"redis","version":"0.4.1"}}`, []string{
			"refused ACL policy ops: an apply stops here: ACL policy ops: ",
			"create ACL policy dev: not written by an apply yet" + after,
			"update Rigger stack platform: 1 release to upgrade" + after,
		}},
		{"a secret whose file is gone", func(t *testing.T, c *readCluster, _ *Runner) {
			t.Helper()
			writeFiles(t, c.plan.BaseDir(), map[string]string{"gone": "a"})
			changePlan(t, c, "!generate:app", "@gone")
			if err := os.Remove(filepath.Join(c.plan.BaseDir(), "gone")); err != nil {
				t.Fatal(err)
			}
		}, "", []string{"refused variable default/jobs/app: an apply stops here: variable default/jobs/app item api_token: "}},
		{"a file of values that is none", func(t *testing.T, c *readCluster, _ *Runner) {
			t.Helper()
			changePlan(t, c, "stack_dir: stack", "stack_dir: stack\n  values: [ops.hcl]\n  sync_registries: [acme]")
		}, "", []string{"refused Rigger stack: an apply stops here: rigger: values: ", "run registry acme: not compared: it is synced at every apply; an apply stops before it, at Rigger stack"}},
		{"registries", func(t *testing.T, c *readCluster, _ *Runner) {
			t.Helper()
			changePlan(t, c, "stack_dir: stack", "stack_dir: stack\n  sync_registries: [acme, own]")
		}, "", []string{"run registry acme: not compared: it is synced at every apply", "run registry own: not compared: it is synced at every apply"}},
		{"a release of another", nil, `{"release":{"namespace":"platform","name":"cache"},"action":"upgrade","takes_over":"ops/other"}`,
			[]string{"refused Rigger stack platform: an apply stops here: the release platform/cache is of ops/other: take it over with norca-deployer apply --adopt, for this run only"}},
		{"a job of nobody", nil, `{"release":{"namespace":"platform","name":"cache"},"action":"install","changes":[{"kind":"Job","name":"web","action":"update","owner":"(no release)"}]}`,
			[]string{"refused Rigger stack platform: an apply stops here: the Job web of the release platform/cache is of no release: take it over with norca-deployer apply --adopt, for this run only"}},
		{"with --adopt", func(_ *testing.T, _ *readCluster, r *Runner) { r.Adopt = true }, `{"release":{"namespace":"platform","name":"cache"},"action":"upgrade","takes_over":"ops/other"}`,
			[]string{"update Rigger stack platform: 1 release to take over"}},
		{"a namespace with secrets", func(t *testing.T, c *readCluster, _ *Runner) {
			t.Helper()
			changePlan(t, c, "stack_dir: stack", "stack_dir: stack\n  prune: true")
		}, `{"release":{"namespace":"platform","name":"cache"},"action":"remove","changes":[{"kind":"Namespace","name":"shop","action":"delete","purge":"2 secret(s)"}]}`,
			[]string{"refused Rigger stack platform: an apply stops here: the secrets of these namespaces would be deleted with them: Namespace shop (2 secret(s)) of the release platform/cache; nothing is applied: "}},
		{"kept without prune", nil, `{"release":{"namespace":"platform","name":"cache"},"action":"remove","changes":[{"kind":"Namespace","name":"shop","action":"delete","purge":"2 secret(s)"}]}`, nil},
		{"what the token may not read", nil, `{"release":{"namespace":"platform","name":"cache"},"action":"unchanged","changes":[{"kind":"Job","name":"web","action":"update","not_checked":"no right"}]}`,
			[]string{"unknown Rigger stack platform: not compared: the token may not read all of it"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := appliedClusterRead(t, clusterPlan)
			if tt.plan != "" {
				f.answers[stackCheckCall] = stackAnswer("send", "values")
				f.answers[stackPlanCall] = answer200 + platform + tt.plan + "]}}"
			}
			r := c.planStacks()
			if tt.set != nil {
				tt.set(t, c, r)
				adopt := r.Adopt
				r = c.planStacks()
				r.Adopt = adopt
			}
			got := clusterOf(t, c, r, "")
			ok := len(got) == len(tt.want)
			for i := range min(len(got), len(tt.want)) {
				ok = ok && strings.HasPrefix(got[i], tt.want[i])
			}
			if !ok {
				t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
		})
	}
}

// A token that the user gave may see only some of the secrets, and an apply uses
// another one.
func TestPreviewCluster_ShortList(t *testing.T) {
	c, f := appliedClusterRead(t, clusterPlan)
	f.answers["GET /v1/secrets"] = answer200 + `[{"Path":"db/other"}]`
	sameLines(t, clusterOf(t, c, c.runner(), ""), []string{"create secret default/db/app: the cluster has none"})
	sameLines(t, clusterOf(t, c, c.runner(), planSecretMark+"-given"), []string{
		"unknown secret default/db/app: not compared: the given token sees none, which can be a right that it lacks",
	})
}
