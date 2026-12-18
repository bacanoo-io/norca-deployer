module github.com/bacanoo-io/norca-deployer

go 1.27.5

// The Norca API client and the controller SDK of the checkout next to this
// repository, as in norca-platform. Only cmd/norca-gitops (internal/operator)
// imports them; the norca-deployer binary must not (a test may: one of
// internal/gitops keeps the hash of the values of a stack check that of the
// API, one of internal/engine the link CA wire structs those of the API).
// The one exception is api/mtls/linkca, the offline link CA of region links,
// which uses the standard library only: the deployer signs the link
// intermediates with it.
//
// The Rigger library of the same checkout packs every stack that both
// programs send to the servers (internal/gitops, Engine.Package), as norca
// rigger packs it. It is built with the hcl and go-cty forks of the
// organization, as Norca is: a replace applies only in the main module, so
// this one names them too, at the versions of rigger/go.mod.
replace (
	github.com/bacanoo-io/norca/norca/api => ../norca/norca/api
	github.com/bacanoo-io/norca/norca/controller => ../norca/norca/controller
	github.com/bacanoo-io/norca/rigger => ../norca/rigger
	github.com/hashicorp/hcl/v2 => github.com/bacanoo-io/hcl/v2 v2.25.1-norca.1
	github.com/zclconf/go-cty => github.com/bacanoo-io/go-cty v1.20.0
)

require (
	github.com/ProtonMail/go-crypto v1.5.2
	github.com/bacanoo-io/norca-pki v0.3.2
	github.com/bacanoo-io/norca/norca/api v0.0.0-20230103221135-ce00d683f9be
	github.com/bacanoo-io/norca/norca/controller v0.0.0-00010101000000-000000000000
	github.com/bacanoo-io/norca/rigger v0.0.0
	github.com/go-git/go-billy/v5 v5.9.0
	github.com/go-git/go-billy/v6 v6.0.0-beta.1
	github.com/go-git/go-git/v5 v5.19.2
	github.com/go-git/go-git/v6 v6.0.0-beta.1
	github.com/hashicorp/cronexpr v1.1.3
	github.com/hashicorp/hcl v1.0.0
	github.com/hashicorp/hcl/v2 v2.25.0
	github.com/nats-io/nkeys v0.4.17
	github.com/pkg/sftp v1.13.13
	github.com/spf13/cobra v1.10.2
	github.com/spf13/pflag v1.0.9
	github.com/zclconf/go-cty v1.20.0
	golang.org/x/crypto v0.60.0
	golang.org/x/net v0.64.0
	gopkg.in/yaml.v3 v3.0.1
)

require (
	dario.cat/mergo v1.0.0 // indirect
	github.com/Microsoft/go-winio v0.6.2 // indirect
	github.com/agext/levenshtein v1.2.1 // indirect
	github.com/apparentlymart/go-textseg/v15 v15.0.0 // indirect
	github.com/apparentlymart/go-textseg/v17 v17.0.1 // indirect
	github.com/cloudflare/circl v1.6.3 // indirect
	github.com/cyphar/filepath-securejoin v0.6.1 // indirect
	github.com/emirpasic/gods v1.18.1 // indirect
	github.com/go-git/gcfg v1.5.1-0.20230307220236-3a3c6141e376 // indirect
	github.com/go-git/gcfg/v2 v2.0.2 // indirect
	github.com/golang/groupcache v0.0.0-20241129210726-2c02b8208cf8 // indirect
	github.com/google/go-cmp v0.7.0 // indirect
	github.com/gorilla/websocket v1.5.0 // indirect
	github.com/hashicorp/errwrap v1.0.0 // indirect
	github.com/hashicorp/go-cleanhttp v0.5.2 // indirect
	github.com/hashicorp/go-multierror v1.1.1 // indirect
	github.com/hashicorp/go-rootcerts v1.0.2 // indirect
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	github.com/jbenet/go-context v0.0.0-20150711004518-d14ea06fba99 // indirect
	github.com/kevinburke/ssh_config v1.6.0 // indirect
	github.com/kr/fs v0.1.0 // indirect
	github.com/mitchellh/go-homedir v1.1.0 // indirect
	github.com/mitchellh/go-wordwrap v1.0.1 // indirect
	github.com/mitchellh/mapstructure v1.5.0 // indirect
	github.com/pjbgf/sha1cd v0.7.0 // indirect
	github.com/sergi/go-diff v1.4.0 // indirect
	github.com/skeema/knownhosts v1.3.1 // indirect
	github.com/vmihailenco/msgpack/v5 v5.3.5 // indirect
	github.com/vmihailenco/tagparser/v2 v2.0.0 // indirect
	github.com/xanzy/ssh-agent v0.3.3 // indirect
	golang.org/x/exp v0.0.0-20260410095643-746e56fc9e2f // indirect
	golang.org/x/mod v0.42.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	golang.org/x/tools v0.52.0 // indirect
	gopkg.in/warnings.v0 v0.1.2 // indirect
)
