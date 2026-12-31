// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// vmPlan is libvirtPlan with libvirt and one pool on both Linux clients.
func vmPlan() *DeploymentPlan {
	p := libvirtPlan()
	p.Libvirt = &LibvirtConfig{}
	p.VM = &VMConfig{Pools: []VMPool{{Name: "local", Path: "/var/lib/norca-vms"}}}
	return p
}

func vmHostNames(p *DeploymentPlan) []string {
	var res []string
	for i := range p.Inventory.Masters {
		if n := &p.Inventory.Masters[i]; p.VMSelects(n, true) {
			res = append(res, NodeKey(n))
		}
	}
	for i := range p.Inventory.Clients {
		if n := &p.Inventory.Clients[i]; p.VMSelects(n, false) {
			res = append(res, NodeKey(n))
		}
	}
	return res
}

// Without hosts the block is for the clients that libvirt selects, and never for a
// server that runs no client.
func TestVMSelects(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*DeploymentPlan)
		want   []string
	}{
		"no block":            {func(p *DeploymentPlan) { p.VM = nil }, nil},
		"all of libvirt":      {func(*DeploymentPlan) {}, []string{"vm-01", "vm-02"}},
		"libvirt selects one": {func(p *DeploymentPlan) { p.Libvirt.Hosts = []string{"vm-02"} }, []string{"vm-02"}},
		"hosts":               {func(p *DeploymentPlan) { p.VM.Hosts = []string{"10.0.0.11"} }, []string{"vm-01"}},
		"servers of libvirt":  {func(p *DeploymentPlan) { p.Libvirt.Roles = []string{RoleMaster, RoleClient} }, []string{"vm-01", "vm-02"}},
		"a server with a client": {func(p *DeploymentPlan) { p.Inventory.Masters[0].ClientSettings = &ClientSettings{} },
			[]string{"m-01", "vm-01", "vm-02"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := vmPlan()
			tc.change(p)
			if err := p.Validate(); err != nil {
				t.Fatal(err)
			}
			if got := vmHostNames(p); !slices.Equal(got, tc.want) {
				t.Errorf("selected %v, want %v", got, tc.want)
			}
		})
	}
}

func TestVM_Refused(t *testing.T) {
	path := func(s string) func(*DeploymentPlan) {
		return func(p *DeploymentPlan) { p.VM.Pools[0].Path = s }
	}
	second := func(name, path string) func(*DeploymentPlan) {
		return func(p *DeploymentPlan) {
			p.VM.Pools = append(p.VM.Pools, VMPool{Name: name, Path: path})
			p.VM.ImageCache = &VMImageCache{Pool: "local"}
		}
	}
	for name, tc := range map[string]struct {
		change func(*DeploymentPlan)
		want   []string // all of them in the error
	}{
		"no libvirt":      {func(p *DeploymentPlan) { p.Libvirt = nil }, []string{"vm", "libvirt block"}},
		"no daemon":       {func(p *DeploymentPlan) { p.Libvirt.Daemon = new(false) }, []string{"vm", "libvirt.daemon"}},
		"no pool":         {func(p *DeploymentPlan) { p.VM.Pools = nil }, []string{"vm.pools"}},
		"an unknown host": {func(p *DeploymentPlan) { p.VM.Hosts = []string{"vm-09"} }, []string{"vm: hosts[0]", "vm-09", "node scaling"}},
		"a Windows host":  {func(p *DeploymentPlan) { p.VM.Hosts = []string{"win-01"} }, []string{"vm.hosts", "win-01", "Windows"}},
		"a host outside of libvirt": {func(p *DeploymentPlan) {
			p.Libvirt.Hosts, p.VM.Hosts = []string{"vm-01"}, []string{"vm-01", "vm-02"}
		}, []string{"vm.hosts", "vm-02", "libvirt"}},
		"a server without a client": {func(p *DeploymentPlan) {
			p.Libvirt.Roles, p.VM.Hosts = []string{RoleMaster, RoleClient}, []string{"m-01"}
		}, []string{"vm.hosts", "m-01", "client"}},

		"no name":                     {func(p *DeploymentPlan) { p.VM.Pools[0].Name = "" }, []string{"vm.pools[0]", "name"}},
		"a name with a quote":         {func(p *DeploymentPlan) { p.VM.Pools[0].Name = `a"b` }, []string{"vm.pools[0]", "name"}},
		"a name that begins with a -": {func(p *DeploymentPlan) { p.VM.Pools[0].Name = "-fast" }, []string{"vm.pools[0]", `"-fast"`, "at the start and at the end"}},
		"a name that ends with a _":   {func(p *DeploymentPlan) { p.VM.Pools[0].Name = "fast_" }, []string{"vm.pools[0]", `"fast_"`}},
		"a long name":                 {func(p *DeploymentPlan) { p.VM.Pools[0].Name = strings.Repeat("a", 129) }, []string{"vm.pools[0]", "128"}},
		"a name twice":                {second("local", "/srv/other"), []string{"local", "twice"}},
		"a path twice":                {second("other", "/var/lib/norca-vms"), []string{"other", "local", "/var/lib/norca-vms"}},
		"a pool in a pool":            {second("other", "/var/lib/norca-vms/other"), []string{"other", "local", "is inside"}},
		"a pool above one": {func(p *DeploymentPlan) {
			path("/srv/a/b")(p)
			second("other", "/srv/a")(p)
		}, []string{"other", "local", "contains"}},

		"a space before a size": {func(p *DeploymentPlan) { p.VM.Pools[0].Reserved = " 20GiB" }, []string{"vm.pools[local]", `reserved " 20GiB"`}},
		"a space after a size":  {func(p *DeploymentPlan) { p.VM.ImageCache = &VMImageCache{MaxSize: "20GiB "} }, []string{"vm.image_cache", `max_size "20GiB "`}},

		"no path":                 {path(""), []string{"vm.pools[local]", "path"}},
		"a relative path":         {path("norca-vms"), []string{"vm.pools[local]", "norca-vms", "absolute"}},
		"a way out":               {path("/srv/vms/../../etc"), []string{"vm.pools[local]", "has a .."}},
		"a slash at the end":      {path("/srv/vms/"), []string{"vm.pools[local]", "/srv/vms"}},
		"a shell in the path":     {path("/srv/$(id)"), []string{"vm.pools[local]", "letters"}},
		"the root":                {path("/"), []string{"vm.pools[local]", "/"}},
		"a directory of system":   {path("/usr/vms"), []string{"vm.pools[local]", "/usr"}},
		"the one of the deployer": {path("/var/lib/norca-deployer/vms"), []string{"vm.pools[local]", DeployerDir}},
		"in data_dir":             {path("/var/lib/norca/vms"), []string{"vm.pools[local]", "vm-01", "data_dir", "/var/lib/norca"}},
		"around data_dir":         {path("/opt/norca"), []string{"vm.pools[local]", "vm-01"}},
		"in data_dir of one node": {func(p *DeploymentPlan) {
			path("/srv/vms/pool")(p)
			p.Inventory.Clients[1].PathOverrides = &PathConfig{DataDir: "/srv/vms"}
		}, []string{"vm.pools[local]", "vm-02", "data_dir", "/srv/vms"}},
		"in apps_dir": {func(p *DeploymentPlan) {
			path("/srv/apps/vms")(p)
			p.Inventory.Clients[0].PathOverrides = &PathConfig{AppsDir: "/srv/apps"}
		}, []string{"vm.pools[local]", "vm-01", "apps_dir"}},
		"in a host volume": {func(p *DeploymentPlan) {
			path("/srv/shared/vms")(p)
			p.Inventory.Clients[0].ClientSettings.CustomHostVolumes = []HostVolumeConfig{{Name: "shared", Path: "/srv/shared", ReadOnly: true}}
		}, []string{"vm.pools[local]", "vm-01", "host volume shared"}},

		"all is reserved":      {func(p *DeploymentPlan) { p.VM.Pools[0].Reserved = "100%" }, []string{"vm.pools[local]", "reserved", "100%"}},
		"less than nothing":    {func(p *DeploymentPlan) { p.VM.Pools[0].Reserved = "-1%" }, []string{"vm.pools[local]", "reserved"}},
		"no size":              {func(p *DeploymentPlan) { p.VM.Pools[0].Reserved = "much" }, []string{"vm.pools[local]", "reserved", "20GiB"}},
		"an overcommit of 0":   {func(p *DeploymentPlan) { p.VM.Pools[0].Overcommit = new(0.0) }, []string{"vm.pools[local]", "overcommit"}},
		"an unknown pool":      {func(p *DeploymentPlan) { p.VM.ImageCache = &VMImageCache{Pool: "fast"} }, []string{"vm.image_cache", "fast"}},
		"a cache of 0":         {func(p *DeploymentPlan) { p.VM.ImageCache = &VMImageCache{MaxSize: "0"} }, []string{"vm.image_cache", "max_size"}},
		"a cache without unit": {func(p *DeploymentPlan) { p.VM.ImageCache = &VMImageCache{MaxSize: "50%"} }, []string{"vm.image_cache", "max_size"}},
		"two pools, no cache": {func(p *DeploymentPlan) {
			second("other", "/srv/other")(p)
			p.VM.ImageCache = nil
		}, []string{"vm.image_cache", "pool"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := vmPlan()
			for i := range p.Inventory.Clients {
				p.Inventory.Clients[i].ClientSettings = &ClientSettings{}
			}
			tc.change(p)
			err := p.Validate()
			if tc.want == nil {
				if err != nil {
					t.Errorf("refused: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("the plan is accepted")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("the error %q does not have %q", err, w)
				}
			}
		})
	}
}

func TestVM_Accepted(t *testing.T) {
	for name, change := range map[string]func(*DeploymentPlan){
		"all keys": func(p *DeploymentPlan) {
			p.VM.Pools = append(p.VM.Pools, VMPool{Name: "fast", Path: "/srv/fast", Reserved: "20GiB", Overcommit: new(1.5)})
			p.VM.ImageCache = &VMImageCache{Pool: "fast", MaxSize: "100GiB"}
		},
		"names of all forms": func(p *DeploymentPlan) {
			for i, name := range []string{"a", "7", "a.b-c_D", strings.Repeat("a", 128)} {
				p.VM.Pools = append(p.VM.Pools, VMPool{Name: name, Path: "/srv/" + strconv.Itoa(i)})
			}
			p.VM.ImageCache = &VMImageCache{Pool: "a.b-c_D"}
		},
		"nothing reserved":          func(p *DeploymentPlan) { p.VM.Pools[0].Reserved = "0%" },
		"a part of a percent":       func(p *DeploymentPlan) { p.VM.Pools[0].Reserved = "2.5%" },
		"a cache in the only pool":  func(p *DeploymentPlan) { p.VM.ImageCache = &VMImageCache{MaxSize: "100GiB"} },
		"beside the data of a node": func(p *DeploymentPlan) { p.VM.Pools[0].Path = "/opt/norca/vms" },
		"the data_dir of no VM host": func(p *DeploymentPlan) {
			p.Inventory.Masters[0].PathOverrides = &PathConfig{DataDir: "/var/lib/norca-vms"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := vmPlan()
			change(p)
			if err := p.Validate(); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestVM_Warnings(t *testing.T) {
	has := func(p *DeploymentPlan, text string) bool {
		return slices.ContainsFunc(p.Warnings(), func(w string) bool { return strings.Contains(w, text) })
	}
	p := vmPlan()
	if has(p, "vm") {
		t.Errorf("a good plan has %q", p.Warnings())
	}
	p.Inventory.Clients[0].ClientSettings = &ClientSettings{Drivers: []string{"docker", "vm"}}
	if has(p, "vm") {
		t.Errorf("a VM host that lists its driver has %q", p.Warnings())
	}

	p.VM.Hosts = []string{"vm-02"}
	if !has(p, "the VM driver is off on vm-01") {
		t.Errorf("vm in the drivers of another client: %q", p.Warnings())
	}
	p = vmPlan()
	p.Libvirt.Hosts = nil
	p.Inventory.Clients = p.Inventory.Clients[2:]
	if !has(p, "vm selects no node") {
		t.Errorf("no VM host: %q", p.Warnings())
	}
	for _, tc := range []struct {
		cs    ClientSettings
		warns string
	}{
		{ClientSettings{}, ""},
		{ClientSettings{MaxKillTimeout: "1m"}, ""},
		{ClientSettings{MaxKillTimeout: "59s"}, "max_kill_timeout of vm-01 is 59s"},
		{ClientSettings{Extra: `max_kill_timeout = "30s"`}, "max_kill_timeout of vm-01 is 30s"},
		{ClientSettings{Extra: `max_kill_timeout = "2m"`}, ""},
		{ClientSettings{Extra: "max_kill_timeout = \"30s\"\n\"key\" = 1"}, ""}, // nobody can read it here
	} {
		p = vmPlan()
		p.Inventory.Clients[0].ClientSettings = &tc.cs
		if got := has(p, "max_kill_timeout"); got != (tc.warns != "") || !has(p, tc.warns) && got {
			t.Errorf("%+v: %q", tc.cs, p.Warnings())
		}
		p.VM.Hosts = []string{"vm-02"}
		if has(p, "max_kill_timeout") {
			t.Errorf("%+v on no VM host: %q", tc.cs, p.Warnings())
		}
	}
	p = vmPlan()
	p.Libvirt.DisableGuestsService = new(false)
	if !has(p, "libvirt-guests") {
		t.Errorf("libvirt-guests on: %q", p.Warnings())
	}
}

func TestVM_Load(t *testing.T) {
	const head = "metadata: {name: prod}\ninventory:\n  masters: [{host: 10.0.0.1}]\n  clients: [{host: 10.0.0.11, hostname: vm-01}]\nlibvirt: {}\n"
	load := func(name, text string) (*DeploymentPlan, error) {
		file := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return LoadFromFile(file)
	}
	yaml, err := load("plan.yaml", head+`
vm:
  hosts: [vm-01]
  pools:
    - {name: local, path: /srv/vms, reserved: 10%, overcommit: 1.5}
  image_cache: {pool: local, max_size: 100GiB}
`)
	if err != nil {
		t.Fatal(err)
	}
	hcl, err := load("plan.hcl", `
metadata { name = "prod" }
inventory {
  masters { host = "10.0.0.1" }
  clients {
    host     = "10.0.0.11"
    hostname = "vm-01"
  }
}
libvirt {}
vm {
  hosts = ["vm-01"]
  pools "local" {
    path       = "/srv/vms"
    reserved   = "10%"
    overcommit = 1.5
  }
  image_cache {
    pool     = "local"
    max_size = "100GiB"
  }
}
`)
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]*DeploymentPlan{"yaml": yaml, "hcl": hcl} {
		if len(p.VM.Pools) != 1 {
			t.Fatalf("%s: %+v", name, p.VM)
		}
		pool := p.VM.Pools[0]
		if pool.Name != "local" || pool.Path != "/srv/vms" || pool.Reserved != "10%" || pool.Overcommit == nil || *pool.Overcommit != 1.5 ||
			*p.VM.ImageCache != (VMImageCache{Pool: "local", MaxSize: "100GiB"}) || !slices.Equal(p.VM.Hosts, []string{"vm-01"}) {
			t.Errorf("%s: %+v, cache %+v", name, p.VM, p.VM.ImageCache)
		}
	}

	for name, text := range map[string]string{
		"an empty block":            "vm:\n",
		"an unknown key":            "vm: {pools: [{name: local, path: /srv/vms}], socket: /run/x}\n",
		"an unknown key of a pool":  "vm: {pools: [{name: local, path: /srv/vms, size: 1}]}\n",
		"an unknown key of a cache": "vm: {pools: [{name: local, path: /srv/vms}], image_cache: {size: 1}}\n",
	} {
		if _, err := load("plan.yaml", head+text); err == nil || !strings.Contains(err.Error(), "vm") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestVMPool_Shrinks(t *testing.T) {
	pool := func(reserved string, overcommit float64) *VMPool {
		p := &VMPool{Reserved: reserved}
		if overcommit != 0 {
			p.Overcommit = &overcommit
		}
		return p
	}
	for _, tc := range []struct {
		name        string
		before, now *VMPool
		want        bool
	}{
		{"the same", pool("20GiB", 2), pool("20GiB", 2), false},
		{"the defaults written out", pool("", 0), pool("10%", 1), false},
		{"another way to write it", pool("10%", 0), pool("10.0%", 0), false},
		{"more reserved", pool("", 0), pool("11%", 0), true},
		{"less reserved", pool("", 0), pool("9%", 0), false},
		{"a larger size reserved", pool("1GiB", 0), pool("1025MiB", 0), true},
		{"a smaller size reserved", pool("1GiB", 0), pool("1000MiB", 0), false},
		{"less overcommit", pool("", 0), pool("", 0.9), true},
		{"more overcommit", pool("", 0), pool("", 1.1), false},
		{"less overcommit and less reserved", pool("", 2), pool("5%", 1.5), true},
		{"a size after a part", pool("10%", 0), pool("1GiB", 0), true},
		{"a part after a size", pool("1GiB", 0), pool("10%", 0), true},
	} {
		if got := tc.now.Shrinks(tc.before); got != tc.want {
			t.Errorf("%s: %t, want %t", tc.name, got, tc.want)
		}
	}
}
