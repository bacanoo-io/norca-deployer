// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// Admission policies, object kinds, objects and external services are
// imported in the form Norca reads them in a module; the kinds of Norca and
// its operators, objects a controller manages, objects of a release,
// aliases and names a resource file can't have are left out.
func TestImporter_Kinds(t *testing.T) {
	t.Parallel()

	api := statusAPI{
		"/v1/releases": `[{"Status":{"resources":[{"type":"object","namespace":"shop","name":"by-a-release"},` +
			`{"type":"external-service","namespace":"shop","name":"cache-primary"}]}}]`,
		"/v1/admission-policies": `[{"Name":"no-latest","Action":"warn","Match":{"Namespaces":null,"Resources":["job"]},` +
			`"Rules":[{"Expression":"true","Message":"m"}],"CreateIndex":4},{"Name":"Bad Name","Action":"deny"}]`,
		"/v1/object-kinds": `[{"Group":"example.com","Kind":"Widget","Namespaced":true,"Schema":"{}","Version":3,` +
			`"Rules":[{"Expression":"self.spec.size > 0","Message":"size"}],"Columns":[{"Name":"Size","Path":"spec.size"}],"Scale":{"SpecPath":"spec.size"}},` +
			`{"Group":"rigger.norca.io","Kind":"Operation","Namespaced":true,"Schema":"{}"},` +
			`{"Group":"norca.io","Kind":"NodeGroup","Schema":"{}"},` +
			`{"Group":"hooks.example.com","Kind":"Hooked","Namespaced":true,"Schema":"{}","Webhooks":[{"Name":"v","URL":"https://x"}]}]`,
		"/v1/objects/example.com/Widget": `[` +
			`{"Name":"w-1","Namespace":"shop","Labels":{"Team":"a"},"Spec":{"Size":3},"Status":{"ready":true},"Generation":2,"Finalizers":["x"]},` +
			`{"Name":"managed","Namespace":"shop","ManagedBy":"workload:shop/ctl"},` +
			`{"Name":"child","Namespace":"shop","Owners":[{"Kind":"Parent"}]},` +
			`{"Name":"by-a-release","Namespace":"shop"},` +
			`{"Name":"Upper","Namespace":"shop"}]`,
		"/v1/objects/hooks.example.com/Hooked": `[]`,
		"/v1/services/external": `[` +
			`{"ServiceName":"billing","Namespace":"shop","Address":"10.0.0.5","Port":5432,"Tags":["db"],"Meta":{"Owner":"fin"},` +
			`"External":{"Kind":"address","LocalID":"billing","DeregisterCriticalAfter":60000000000,` +
			`"Checks":[{"Type":"tcp","TCP":"10.0.0.5:5432","Interval":10000000000,"Timeout":2000000000}],` +
			`"CheckedBy":{"NodePool":"edge","Datacenters":["dc1"]}}},` +
			`{"ID":"named-1","ServiceName":"named","Namespace":"shop","Address":"10.0.0.6","External":{"Kind":"address"}},` +
			// Two registrations of one service by their IDs, and one a
			// release owns by its ID (doc/errors.md 8.4).
			`{"ID":"db-1","ServiceName":"db","Namespace":"shop","Address":"10.0.1.1","External":{"Kind":"address"}},` +
			`{"ID":"db-2","ServiceName":"db","Namespace":"shop","Address":"10.0.1.2","External":{"Kind":"address"}},` +
			`{"ID":"cache-primary","ServiceName":"cache","Namespace":"shop","Address":"10.0.1.3","External":{"Kind":"address"}},` +
			`{"ServiceName":"cname","Namespace":"shop","Address":"db.example.com","External":{"Kind":"alias"}},` +
			`{"ServiceName":"job-svc","Namespace":"shop","Address":"10.0.0.9"}]`,
	}

	res, err := (&Importer{Client: api, Kinds: map[string]bool{KindAdmissionPolicy: true, KindObjectKind: true, KindCustomObject: true, KindExternalService: true}}).Import(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"cluster/admission-policies/no-latest.admission.hcl": "admission \"no-latest\" {\n  action = \"warn\"\n  match = {\n    resources = [\"job\"]\n  }\n" +
			"  rules = [{\n    expression = \"true\"\n    message    = \"m\"\n  }]\n}\n",
		"cluster/object-kinds/widget-example-com.kind.hcl": "kind \"widget-example-com\" {\n  name       = \"Widget\"\n  group      = \"example.com\"\n  namespaced = true\n" +
			"  schema     = \"{}\"\n  version    = 3\n  rule {\n    expression = \"self.spec.size > 0\"\n    message    = \"size\"\n  }\n  columns {\n    column \"Size\" {\n      path = \"spec.size\"\n    }\n  }\n" +
			"  scale {\n    spec_path = \"spec.size\"\n  }\n}\n",
		"namespaces/shop/objects/w-1.object.hcl": "object \"w-1\" {\n  kind = \"example.com/Widget\"\n  labels = {\n    Team = \"a\"\n  }\n  spec = {\n    Size = 3\n  }\n}\n",
	}
	for name, data := range want {
		if got := string(res.Files[name]); got != data {
			t.Errorf("%s:\n%s\nwant\n%s", name, got, data)
		}
	}

	// An external service is written in the file format of norca service
	// apply, which the servers decode it with.
	wantExternal := map[string]string{
		"namespaces/shop/services/billing.external.hcl": `external "billing" { address = "10.0.0.5" port = 5432 tags = ["db"] meta = { Owner = "fin" } ` +
			`deregister_critical_after = "1m0s" check { type = "tcp" tcp = "10.0.0.5:5432" interval = "10s" timeout = "2s" } ` +
			`checked_by { node_pool = "edge" datacenters = ["dc1"] } }`,
		"namespaces/shop/services/named-1.external.hcl": `external "named" { id = "named-1" address = "10.0.0.6" }`,
		"namespaces/shop/services/db-1.external.hcl":    `external "db" { id = "db-1" address = "10.0.1.1" }`,
		"namespaces/shop/services/db-2.external.hcl":    `external "db" { id = "db-2" address = "10.0.1.2" }`,
	}
	for name, data := range wantExternal {
		if got := squash(string(res.Files[name])); got != data {
			t.Errorf("%s:\n%s\nwant\n%s", name, got, data)
		}
	}
	if len(res.Files) != len(want)+len(wantExternal) {
		t.Errorf("files %v", keys(res.Files))
	}

	skipped := strings.Join(res.Skipped, "\n")
	for _, s := range []string{
		"admission-policy Bad Name: the name is no name of a resource file",
		"object-kind hooks.example.com/Hooked: it has webhooks",
		`object example.com/Widget shop/managed: a controller manages it (managed by "workload:shop/ctl"`,
		"object example.com/Widget shop/child: a controller manages it",
		"object example.com/Widget shop/by-a-release: a release owns it",
		"object example.com/Widget shop/Upper: the name is no name of a resource file",
		"external-service shop/cname: an alias",
		"external-service shop/cache-primary: a release owns it",
	} {
		if !strings.Contains(skipped, s) {
			t.Errorf("not skipped: %s\nskipped:\n%s", s, skipped)
		}
	}
	if strings.Contains(skipped+strings.Join(keys(res.Files), " "), "norca.io") {
		t.Errorf("a kind of Norca is named:\n%s", skipped)
	}
}

// The fields the servers write are left out of nested objects too; a
// nested name is content, and the user's maps keep their keys.
func TestCleanAPI(t *testing.T) {
	t.Parallel()

	got := cleanAPI("Limits", []any{map[string]any{"Hash": "x", "Region": "global", "Name": "n", "RegionLimit": map[string]any{"CPU": 1.0, "DiskMB": nil}}})
	want := []any{map[string]any{"region": "global", "name": "n", "region_limit": map[string]any{"cpu": 1.0}}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("cleanAPI %v, want %v", got, want)
	}
	if m := cleanAPI("Meta", map[string]any{"Owner": "x"}).(map[string]any); m["Owner"] != "x" {
		t.Fatalf("a user's map changed: %v", m)
	}
}

func TestResourceLabel(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		"Widget-example.com":    "widget-example-com",
		"--a__b--":              "a__b",
		strings.Repeat("x", 70): strings.Repeat("x", 63),
	} {
		if got := resourceLabel(in); got != want {
			t.Errorf("resourceLabel(%q) = %q, want %q", in, got, want)
		}
	}
	if !reservedGroup("norca.io") || !reservedGroup("rigger.norca.io") || reservedGroup("example.com") || reservedGroup("notnorca.io") {
		t.Error("reservedGroup")
	}
}
