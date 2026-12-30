// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package disks

import (
	"strings"
	"testing"
)

func TestShared(t *testing.T) {
	disk := func(name string, ids ...string) Disk {
		d := Disk{Name: name}
		for _, id := range ids {
			kind, value, _ := strings.Cut(id, "=")
			d.add(kind, value)
		}
		return d
	}
	use := func(action Action, below ...string) Use {
		return Use{Name: "vms", Device: testLink, Path: "/dev/" + strings.Join(below, "+"), Action: action, Below: below}
	}
	one := Node{Name: "a", Disks: []Disk{disk("sda", "serial=S0"), disk("sdb", "wwn=naa.5000C5", "serial=S1")}, Uses: []Use{use(Format, "sdb")}}
	with := func(n Node, change func(n *Node)) Node { change(&n); return n }
	for name, tc := range map[string]struct {
		nodes []Node
		err   string // of the node a
	}{
		"alone":               {nodes: []Node{one}},
		"other disks":         {nodes: []Node{one, {Name: "b", Disks: []Disk{disk("sdb", "wwn=0x5000c6", "serial=S2")}}}},
		"the same WWN":        {nodes: []Node{one, {Name: "b", Disks: []Disk{disk("sdx", "wwn=0x5000c5")}}}, err: "the node b sees the disk"},
		"the same serial":     {nodes: []Node{one, {Name: "b", Disks: []Disk{disk("sdx", "serial=S1")}}}, err: "serial number s1"},
		"from the last apply": {nodes: []Node{one, {Name: "b", Noted: true, Disks: []Disk{disk("sdx", "serial=S1")}}}, err: "did not read that node"},
		"two namespaces of one controller": {nodes: []Node{
			with(one, func(n *Node) { n.Disks = append(n.Disks[:2:2], disk("sdc", "wwn=eui.02", "serial=S1")) }),
			{Name: "b", Disks: []Disk{disk("sdx", "wwn=eui.03", "serial=S1")}},
		}},
		"the same serial, one without a WWN": {nodes: []Node{
			with(one, func(n *Node) { n.Disks = []Disk{disk("sdb", "serial=S1")} }),
			{Name: "b", Disks: []Disk{disk("sdx", "wwn=eui.03", "serial=S1")}},
		}, err: "serial number s1"},
		"a serial is no WWN":      {nodes: []Node{one, {Name: "b", Disks: []Disk{disk("sdx", "wwn=S1")}}}},
		"nothing to compare":      {nodes: []Node{with(one, func(n *Node) { n.Disks = []Disk{disk("sdb", "serial=0000", "wwn=")} })}, err: "tells neither"},
		"a disk that is unknown":  {nodes: []Node{with(one, func(n *Node) { n.Disks = nil })}, err: "tells neither"},
		"a volume without a disk": {nodes: []Node{with(one, func(n *Node) { n.Uses = []Use{use(Format)} })}, err: "nobody can say which disk"},
		"two ways to a disk": {nodes: []Node{with(one, func(n *Node) {
			n.Disks = append(n.Disks[:2:2], disk("sdc", "serial=S1"))
		})}, err: "a second time as sdc"},
		"the second disk of a volume": {nodes: []Node{
			with(one, func(n *Node) { n.Uses = []Use{use(Adopt, "sda", "sdb")} }),
			{Name: "b", Disks: []Disk{disk("sdx", "serial=S1")}},
		}, err: "the node b sees"},
		"a disk that is mounted already": {nodes: []Node{
			with(one, func(n *Node) { n.Uses = []Use{use(Keep, "sdb")} }),
			{Name: "b", Disks: []Disk{disk("sdx", "serial=S1")}},
		}},
		"two entries, one disk": {nodes: []Node{with(one, func(n *Node) {
			n.Uses = []Use{use(Format, "sdb"), use(Format, "sdb")}
		})}, err: "are the same disk"},
		"a file system on two nodes": {nodes: []Node{
			with(one, func(n *Node) { n.Uses = []Use{{Name: "vms", Path: "/dev/sdb", Action: Mount, UUID: uuidA}} }),
			{Name: "b", UUIDs: map[string]string{"data": uuidA}},
		}, err: "Two nodes must not mount it"},
	} {
		t.Run(name, func(t *testing.T) {
			res := Shared(tc.nodes)
			if len(res["b"]) > 0 {
				t.Errorf("the node b: %v", res["b"])
			}
			errs := res["a"]
			if tc.err == "" {
				if len(errs) > 0 {
					t.Fatal(errs)
				}
				return
			}
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), tc.err) {
				t.Fatalf("want one error with %q, got %v", tc.err, errs)
			}
		})
	}

	// Two nodes that both want it are both refused.
	two := with(one, func(n *Node) { n.Name = "b" })
	if res := Shared([]Node{one, two}); len(res["a"]) != 1 || len(res["b"]) != 1 {
		t.Errorf("two nodes with one disk: %v", res)
	}
}
