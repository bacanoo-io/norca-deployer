package main

import (
	"strings"
	"testing"
)

func TestSystemdUnit(t *testing.T) {
	t.Parallel()

	s := &serviceSpec{
		Name: "norca-platform", User: "norca-deployer", Binary: "/usr/local/bin/norca-deployer",
		Config: "/etc/norca deployer/norca-tree.hcl", EnvFile: "/etc/norca-deployer/tree.env", Mode: "plan-only",
		SecretKeyFile: "/etc/norca-deployer/master.key",
	}
	if err := s.check(); err != nil {
		t.Fatal(err)
	}
	unit := systemdUnit(s)

	for _, want := range []string{
		"Description=Norca tree watch (norca-platform)\n",
		"User=norca-deployer\nGroup=norca-deployer\n",
		`ExecStart=/usr/local/bin/norca-deployer tree watch --config "/etc/norca deployer/norca-tree.hcl" --secret-key-file /etc/norca-deployer/master.key --mode plan-only` + "\n",
		"Environment=NORCA_DEPLOYER_EXPERIMENTAL=tree\n",
		"Environment=XDG_CACHE_HOME=/var/cache/norca-platform\n",
		"EnvironmentFile=/etc/norca-deployer/tree.env\n",
		"CacheDirectory=norca-platform\n",
		"Restart=on-failure\n",
		"NoNewPrivileges=yes\n",
		"ProtectSystem=strict\n",
		"ReadWritePaths=/var/cache/norca-platform\n",
		"WantedBy=multi-user.target\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("the unit has no %q:\n%s", want, unit)
		}
	}

	// Root without an environment file: no User= and no EnvironmentFile=.
	unit = systemdUnit(&serviceSpec{Name: "w", Binary: "/bin/nd", Config: "/etc/t.hcl"})
	if strings.Contains(unit, "User=") || strings.Contains(unit, "EnvironmentFile=") || !strings.Contains(unit, "ExecStart=/bin/nd tree watch --config /etc/t.hcl\n") {
		t.Errorf("unit:\n%s", unit)
	}
}

func TestSystemdQuote(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		"/plain/path": "/plain/path",
		"with space":  `"with space"`,
		`a"b`:         `"a\"b"`,
		"100%":        `"100%%"`,
		"$HOME":       `"$$HOME"`,
		"":            `""`,
	} {
		if got := systemdQuote(in); got != want {
			t.Errorf("systemdQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestServiceSpec_Check(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		spec serviceSpec
		want string
	}{
		{serviceSpec{Name: "a b", Config: "/c"}, "--name"},
		{serviceSpec{Name: "../x", Config: "/c"}, "--name"},
		{serviceSpec{Name: "w", Config: "/c", Mode: "heal"}, "--mode"},
		{serviceSpec{Name: "w"}, "--config"},
		{serviceSpec{Name: "w", Config: "/c", User: "a b"}, "--user"},
	} {
		if err := tt.spec.check(); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%+v: %v, want an error with %q", tt.spec, err, tt.want)
		}
	}
}
