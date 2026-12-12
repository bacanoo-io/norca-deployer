module github.com/bacanoo-io/norca-deployer

go 1.27.4

// The Norca API client and the controller SDK of the checkout next to this
// repository, as in norca-platform. Only cmd/norca-gitops (internal/operator)
// and cmd/norca-federation (internal/federation, the API client) import them;
// the norca-deployer binary must not.
replace (
	github.com/bacanoo-io/norca/norca/api => ../norca/norca/api
	github.com/bacanoo-io/norca/norca/controller => ../norca/norca/controller
)

require (
	github.com/ProtonMail/go-crypto v1.5.2
	github.com/bacanoo-io/norca-pki v0.3.2
	github.com/bacanoo-io/norca/norca/api v0.0.0-20230103221135-ce00d683f9be
	github.com/bacanoo-io/norca/norca/controller v0.0.0-00010101000000-000000000000
	github.com/bacanoo-io/norca/rigger v0.0.0
	github.com/bacanoo-io/norca/rigger/cli v0.0.0-00010101000000-000000000000
	github.com/go-git/go-billy/v6 v6.0.0-beta.1
	github.com/go-git/go-git/v6 v6.0.0-beta.1
	github.com/hashicorp/cronexpr v1.1.2
	github.com/hashicorp/hcl v1.0.1-0.20201016140508-a07e7d50bbee
	github.com/hashicorp/hcl/v2 v2.25.0
	github.com/nats-io/nkeys v0.4.17
	github.com/pkg/sftp v1.13.13
	github.com/spf13/cobra v1.10.2
	github.com/spf13/pflag v1.0.10
	github.com/zclconf/go-cty v1.20.0
	golang.org/x/crypto v0.59.0
	golang.org/x/net v0.63.0
	gopkg.in/yaml.v3 v3.0.1
)

require (
	dario.cat/mergo v1.0.0 // indirect
	github.com/Microsoft/go-winio v0.6.2 // indirect
	github.com/agext/levenshtein v1.2.1 // indirect
	github.com/apparentlymart/go-cidr v1.0.1 // indirect
	github.com/apparentlymart/go-textseg/v15 v15.0.0 // indirect
	github.com/apparentlymart/go-textseg/v17 v17.0.1 // indirect
	github.com/bacanoo-io/norca/norca/helper/externalspec v0.0.0 // indirect
	github.com/bacanoo-io/norca/norca/helper/resourcespec v0.0.0 // indirect
	github.com/bacanoo-io/norca/norca/jobspec2 v0.0.0 // indirect
	github.com/bmatcuk/doublestar v1.1.5 // indirect
	github.com/cloudflare/circl v1.6.3 // indirect
	github.com/cyphar/filepath-securejoin v0.4.1 // indirect
	github.com/emirpasic/gods v1.18.1 // indirect
	github.com/go-git/gcfg v1.5.1-0.20230307220236-3a3c6141e376 // indirect
	github.com/go-git/gcfg/v2 v2.0.2 // indirect
	github.com/go-git/go-billy/v5 v5.8.0 // indirect
	github.com/go-git/go-git/v5 v5.17.0 // indirect
	github.com/golang/groupcache v0.0.0-20241129210726-2c02b8208cf8 // indirect
	github.com/google/go-cmp v0.7.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/gorilla/websocket v1.5.3 // indirect
	github.com/hashicorp/errwrap v1.1.0 // indirect
	github.com/hashicorp/go-cleanhttp v0.5.2 // indirect
	github.com/hashicorp/go-cty-funcs v0.0.0-20200930094925-2721b1e36840 // indirect
	github.com/hashicorp/go-multierror v1.1.1 // indirect
	github.com/hashicorp/go-rootcerts v1.0.2 // indirect
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	github.com/jbenet/go-context v0.0.0-20150711004518-d14ea06fba99 // indirect
	github.com/kevinburke/ssh_config v1.6.0 // indirect
	github.com/kr/fs v0.1.0 // indirect
	github.com/mitchellh/go-homedir v1.1.0 // indirect
	github.com/mitchellh/go-wordwrap v1.0.1 // indirect
	github.com/mitchellh/mapstructure v1.5.0 // indirect
	github.com/mitchellh/reflectwalk v1.0.2 // indirect
	github.com/pjbgf/sha1cd v0.7.0 // indirect
	github.com/sergi/go-diff v1.4.0 // indirect
	github.com/skeema/knownhosts v1.3.1 // indirect
	github.com/vmihailenco/msgpack/v5 v5.3.5 // indirect
	github.com/vmihailenco/tagparser/v2 v2.0.0 // indirect
	github.com/xanzy/ssh-agent v0.3.3 // indirect
	github.com/zclconf/go-cty-yaml v1.0.3 // indirect
	golang.org/x/exp v0.0.0-20240823005443-9b4947da3948 // indirect
	golang.org/x/mod v0.42.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	golang.org/x/tools v0.52.0 // indirect
	gopkg.in/warnings.v0 v0.1.2 // indirect
)

// Rigger and its Norca adapter of the checkout next to this repository. The
// norca-federation program embeds them. The modules they need from the same
// repository are replaced alike, as a replace applies only in the main module.
replace (
	github.com/bacanoo-io/norca/norca/helper/externalspec => ../norca/norca/helper/externalspec
	github.com/bacanoo-io/norca/norca/helper/resourcespec => ../norca/norca/helper/resourcespec
	github.com/bacanoo-io/norca/norca/jobspec2 => ../norca/norca/jobspec2
	github.com/bacanoo-io/norca/rigger => ../norca/rigger
	github.com/bacanoo-io/norca/rigger/cli => ../norca/rigger/cli
)

replace github.com/hashicorp/hcl/v2 => github.com/bacanoo-io/hcl/v2 v2.25.1-norca.1

replace github.com/zclconf/go-cty => github.com/bacanoo-io/go-cty v1.20.0
