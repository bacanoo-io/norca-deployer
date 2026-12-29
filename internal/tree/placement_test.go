// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"path/filepath"
	"strings"
	"testing"
)

const placementConfig = `
placement {
  type    = "proxy"
  proxy   = "corp"
  inbound = "none"
}

proxy "corp" {
  type         = "http"
  url          = "http://proxy.corp.example:3128"
  username     = "svc"
  password     = "!enc:secret"
  no_proxy     = ["127.0.0.1", "*.internal"]
  idle_timeout = "60s"
}

proxy "bastion" {
  type              = "ssh"
  host              = "bastion.example.com"
  ssh_user          = "deploy"
  ssh_password      = "pw"
  host_key_checking = "off"
}

git {
  proxy = "none"
}

region "eu-1" {
  address = "https://10.0.0.11:4646"
  placement {
    proxy           = "bastion"
    tls_server_name = "server.eu-1.norca"
  }
}

region "local" {
  address = "http://127.0.0.1:4646"
}
`

func TestPlacement(t *testing.T) {
	dir := t.TempDir()
	cfg, _, err := LoadConfig(writeConfig(t, dir, placementConfig), "")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.HasConnectionLayer() {
		t.Fatal("no connection layer")
	}

	resolved := map[string]string{}
	resolve := func(v string) (string, error) {
		resolved[v] = "plain"
		return "plain", nil
	}

	eu, _ := cfg.Region("eu-1")
	pl, err := cfg.RegionPlacement(eu, eu.Address, "", "", resolve)
	if err != nil {
		t.Fatal(err)
	}
	if pl.Type != PlacementProxy || pl.Path.Name() != "ssh proxy bastion" || pl.TLSServerName != "server.eu-1.norca" || pl.Inbound != InboundNone {
		t.Fatalf("eu-1 %+v via %s", pl, pl.Path.Name())
	}

	// --proxy wins; none is direct; the profile's password is resolved.
	pl, err = cfg.RegionPlacement(eu, eu.Address, "", "corp", resolve)
	if err != nil || pl.Path.Name() != "http proxy corp" || resolved["!enc:secret"] != "plain" {
		t.Fatalf("--proxy corp: %v via %v", err, pl)
	}
	if pl, err = cfg.RegionPlacement(eu, eu.Address, "", ProxyNone, resolve); err != nil || pl.Path.Name() != "direct" {
		t.Fatalf("--proxy none: %v", err)
	}

	// A loopback address is local by default: no proxy, even if the
	// placement of the process names one... once the type says local.
	local, _ := cfg.Region("local")
	if pl, err = cfg.RegionPlacement(local, local.Address, PlacementLocal, "", resolve); err != nil || pl.Path.Name() != "direct" {
		t.Fatalf("local: %v %v", err, pl)
	}
	if _, err := cfg.RegionPlacement(eu, eu.Address, PlacementLocal, "", resolve); err == nil || !strings.Contains(err.Error(), "reaches the agent at 127.0.0.1") {
		t.Fatalf("--placement local of a remote address: %v", err)
	}
	if _, err := cfg.RegionPlacement(local, local.Address, PlacementNode, "corp", resolve); err == nil {
		t.Fatal("a proxy with placement node")
	}
	if _, err := cfg.RegionPlacement(eu, eu.Address, "", "nope", resolve); err == nil || !strings.Contains(err.Error(), "no proxy block") {
		t.Fatalf("an unknown --proxy: %v", err)
	}

	if p, err := cfg.GitPath(resolve); err != nil || p.Name() != "direct" {
		t.Fatalf("git: %v", err)
	}

	t.Setenv("NORCA_ALLOC_ID", "abc")
	if got := (&Config{}).placementType(&RegionConfig{Address: "https://10.0.0.1:4646"}); got != PlacementNode {
		t.Fatalf("auto inside a task: %s", got)
	}
}

func TestPlacement_Refused(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"type":                  {`placement { type = "cloud" }`, `placement type "cloud"`},
		"inbound":               {`placement { inbound = "maybe" }`, `placement inbound "maybe"`},
		"unknown proxy":         {`placement { proxy = "corp" }`, `placement proxy "corp" is no proxy block`},
		"proxy type":            {`proxy "p" { type = "ntlm" }`, `type "ntlm": http, socks5 or ssh`},
		"no url":                {`proxy "p" { type = "http" }`, "url is required"},
		"url and env":           {`proxy "p" { type = "http"` + "\n" + `url = "http://x:1"` + "\n" + `use_env = true }`, "exclude each other"},
		"ssh key":               {`proxy "p" { type = "ssh"` + "\n" + `host = "b"` + "\n" + `ssh_user = "u" }`, "ssh_key_path or ssh_password"},
		"ssh agent":             {`proxy "p" { type = "ssh"` + "\n" + `host = "b"` + "\n" + `ssh_user = "u"` + "\n" + `ssh_agent = false }`, "ssh_agent, ssh_key_path or ssh_password is required"},
		"certificate":           {`proxy "p" { type = "ssh"` + "\n" + `host = "b"` + "\n" + `ssh_user = "u"` + "\n" + `ssh_password = "x"` + "\n" + `ssh_certificate_path = "c" }`, `proxy "p": ssh_certificate_path needs the key of the certificate: set ssh_key_path or ssh_agent`},
		"only a certificate":    {`proxy "p" { type = "ssh"` + "\n" + `host = "b"` + "\n" + `ssh_user = "u"` + "\n" + `ssh_certificate_path = "c" }`, "ssh_certificate_path needs the key"},
		"agent of http":         {`proxy "p" { type = "http"` + "\n" + `url = "http://x:1"` + "\n" + `ssh_agent = true }`, "are keys of a proxy of type ssh"},
		"certificate of socks5": {`proxy "p" { type = "socks5"` + "\n" + `url = "socks5://x:1"` + "\n" + `ssh_certificate_path = "c" }`, "are keys of a proxy of type ssh"},
		"tofu file":             {`proxy "p" { type = "ssh"` + "\n" + `host = "b"` + "\n" + `ssh_user = "u"` + "\n" + `ssh_key_path = "k"` + "\n" + `host_key_checking = "tofu" }`, "tofu_file"},
		"idle":                  {`proxy "p" { type = "http"` + "\n" + `url = "http://x:1"` + "\n" + `idle_timeout = "soon" }`, "idle_timeout"},
		"local remote":          {`region "r" { address = "https://10.0.0.1:4646"` + "\n" + `placement { type = "local" } }`, "reaches the agent at 127.0.0.1"},
		"git proxy":             {`git { proxy = "corp" }`, `git proxy "corp" is no proxy block`},
		"twice":                 {`proxy "p" { type = "http"` + "\n" + `url = "http://x:1" }` + "\n" + `proxy "p" { type = "http"` + "\n" + `url = "http://x:1" }`, "given twice"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := LoadConfig(writeConfig(t, t.TempDir(), tc.body), "")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}

	if (&Config{}).HasConnectionLayer() {
		t.Fatal("an empty configuration has a connection layer")
	}
}

// A proxy of the type ssh takes the agent and a certificate; the file is relative to the
// configuration, like that of the key.
func TestProfile_AgentAndCertificate(t *testing.T) {
	dir := t.TempDir()
	cfg, _, err := LoadConfig(writeConfig(t, dir, `
proxy "jump" {
  type                 = "ssh"
  host                 = "bastion"
  ssh_user             = "deploy"
  ssh_agent            = true
  ssh_certificate_path = "keys/deploy-cert.pub"
}
`), "")
	if err != nil {
		t.Fatal(err)
	}
	p, err := cfg.Profile("jump", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !p.SSHAgent || p.SSHCertificatePath != cfg.Path("keys/deploy-cert.pub") || !filepath.IsAbs(p.SSHCertificatePath) {
		t.Errorf("got %+v", p)
	}
}
