// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Command norca-federation publishes the configuration package of a
// federation of Norca regions (package federation).
//
//	norca-federation publish <dir> -key <file> [-message <text>] [-allowed-kind <k>]... [-vendor-out <dir>]
//	norca-federation status [-region <r>]
//	norca-federation history
//	norca-federation origin check -to <r> -region-token <r>=<file>...
//	norca-federation version
//
// The Norca API is read from the environment as the norca command reads it
// (NORCA_ADDR, NORCA_TOKEN, NORCA_REGION and the TLS variables); a publish
// goes to the origin region. The password of the signing key is
// NORCA_FEDERATION_KEY_PASSWORD (empty: the key has none). The modules and
// parts of sources are fetched as the rigger command fetches them, into
// RIGGER_CACHE_DIR (else rigger in the cache directory of the user), with
// RIGGER_GLOBAL_REGISTRY; a git repository over ssh is read with the keys of
// the ssh agent, any other anonymously.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/rigger/fetch"

	"github.com/bacanoo-io/norca-deployer/internal/federation"
)

// version is set at build time (-ldflags "-X main.version=...").
var version = "dev"

// The environment the program reads besides the Norca API's.
const (
	keyPasswordEnv    = "NORCA_FEDERATION_KEY_PASSWORD"
	cacheDirEnv       = "RIGGER_CACHE_DIR"
	globalRegistryEnv = "RIGGER_GLOBAL_REGISTRY"
)

// The exit codes: a failed command, and a command line that is not one.
const (
	exitFailure = 1
	exitUsage   = 2
)

// usage is the help of the program.
const usage = `Usage:
  norca-federation publish <dir> -key <file> [-message <text>] [-allowed-kind <k>]... [-vendor-out <dir>] [-lineage <id>]
  norca-federation status [-region <r>]
  norca-federation history
  norca-federation origin check -to <r> -region-token <r>=<file>...
  norca-federation version

publish vendors the stack of <dir>, checks it as a configuration package
without values and with each regions/<region>.vars.hcl, signs it for the next
version of the federation and the lineage of the config of the origin (the id
status shows; it changes when the config is made again, and a package signed
for another lineage is refused everywhere), and publishes it in the origin
region. With -lineage it signs nothing unless the origin reports that lineage.

status shows the pointer of the federation and the lineage of its config as a
region holds them (-region: that region, with the token in use) and the
configuration binding of the region,
the Binding federation of norca-system: its phase, the revision it applied
last, its last error and the resources it holds ("Binding: not written yet"
without one; a Binding the token may not read is one "Binding:" line that
says so, and the rest is printed as always); history lists the published
versions, newest first.

origin check asks each region it has a token file for (-region-token, the file
holds the token; at least that of -to) for its pointer, and warns when -to does
not hold the highest one, holds none, answered with an error, or no region gave
its pointer. A region whose answer is an error (it is down, or it refused the
token: a token is valid in its own region only) is printed as "error:" with
the error, and a region of the federation (as the regions asked list them)
without a token file as "not asked". Each such region is named in a warning
too, as its pointer may be the highest: give every region a token file. The
exit code is 1 when there is a warning.
`

// errUsage marks an error of the command line.
var errUsage = errors.New("usage")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)

	stop()
	os.Exit(code)
}

// run runs the command line args and returns the exit code.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)

		return exitUsage
	}

	var err error

	switch args[0] {
	case "publish":
		err = runPublish(ctx, args[1:], stdout, stderr)
	case "status":
		err = runStatus(ctx, args[1:], stdout, stderr)
	case "history":
		err = runHistory(ctx, args[1:], stdout, stderr)
	case "origin":
		err = runOrigin(ctx, args[1:], stdout, stderr)
	case "version", "-version", "--version":
		_, err = fmt.Fprintln(stdout, version)
	case "help", "-h", "-help", "--help":
		_, err = fmt.Fprint(stdout, usage)
	default:
		err = fmt.Errorf("%w: unknown command %q", errUsage, args[0])
	}

	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errWarning):
		return exitFailure
	case errors.Is(err, errUsage):
		_, _ = fmt.Fprintf(stderr, "norca-federation: %v\n\n%s", strings.TrimPrefix(err.Error(), errUsage.Error()+": "), usage)

		return exitUsage
	default:
		_, _ = fmt.Fprintf(stderr, "norca-federation: %v\n", err)

		return exitFailure
	}
}

// publishFlags are the flags and the argument of publish.
type publishFlags struct {
	dir          string
	key          string
	message      string
	allowedKinds []string
	vendorOut    string
	lineage      string
}

// parsePublish reads the command line of publish: the stack directory and
// the flags, before or after it.
func parsePublish(args []string, stderr io.Writer) (*publishFlags, error) {
	f := &publishFlags{}

	fs := flag.NewFlagSet("norca-federation publish", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&f.key, "key", "", "the signing key, an encrypted private key (its password in "+keyPasswordEnv+")")
	fs.StringVar(&f.message, "message", "", "the message of the history entry of the version")
	fs.Func("allowed-kind", "a kind of object the package may carry besides the configuration kinds (repeatable)", func(s string) error {
		f.allowedKinds = append(f.allowedKinds, s)

		return nil
	})
	fs.StringVar(&f.vendorOut, "vendor-out", "", "also write the vendored stack into this new or empty directory, for review")
	fs.StringVar(&f.lineage, "lineage", "", "the lineage the config of the origin must have (as status shows it): nothing is signed for another one")

	positional, err := parseInterspersed(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, err
		}

		return nil, fmt.Errorf("%w: %w", errUsage, err)
	}

	if len(positional) != 1 {
		return nil, fmt.Errorf("%w: publish takes one stack directory, got %d arguments", errUsage, len(positional))
	}

	if f.key == "" {
		return nil, fmt.Errorf("%w: publish needs -key", errUsage)
	}

	f.dir = positional[0]

	return f, nil
}

// parseInterspersed parses args with fs, flags before and after the
// positional arguments, and returns the positional ones. Everything after
// "--" is positional.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string

	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}

		rest := fs.Args()
		if len(rest) == 0 {
			return positional, nil
		}

		if consumed := len(args) - len(rest); consumed > 0 && args[consumed-1] == "--" {
			return append(positional, rest...), nil
		}

		positional = append(positional, rest[0])
		args = rest[1:]
	}
}

// parseStatus reads the command line of status: the optional -region.
func parseStatus(args []string, stderr io.Writer) (region string, err error) {
	fs := flag.NewFlagSet("norca-federation status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&region, "region", "", "ask this region (the request goes to it with the token in use) instead of the region of the environment")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return "", err
		}

		return "", fmt.Errorf("%w: %w", errUsage, err)
	}

	if fs.NArg() != 0 {
		return "", fmt.Errorf("%w: status takes no arguments, got %d", errUsage, fs.NArg())
	}

	return region, nil
}

// parseNoArgs checks that a command that takes only flags-less input got none.
func parseNoArgs(name string, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("norca-federation "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}

		return fmt.Errorf("%w: %w", errUsage, err)
	}

	if fs.NArg() != 0 {
		return fmt.Errorf("%w: %s takes no arguments, got %d", errUsage, name, fs.NArg())
	}

	return nil
}

// originCheckFlags are the flags of origin check: the region that would
// become the origin, and the token file of each region to ask.
type originCheckFlags struct {
	to     string
	tokens map[string]string
}

// parseOriginCheck reads the command line of origin check: -to and one
// -region-token <region>=<file> for each region to ask, the one of -to
// included.
func parseOriginCheck(args []string, stderr io.Writer) (*originCheckFlags, error) {
	f := &originCheckFlags{tokens: map[string]string{}}

	fs := flag.NewFlagSet("norca-federation origin check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&f.to, "to", "", "the region that is to become the origin")
	fs.Func("region-token", "<region>=<file>: the file with the token for that region (repeatable)", func(s string) error {
		region, file, ok := strings.Cut(s, "=")
		if !ok || region == "" || file == "" {
			return fmt.Errorf("%q is not <region>=<file>", s)
		}

		if _, dup := f.tokens[region]; dup {
			return fmt.Errorf("region %s has two token files", region)
		}

		f.tokens[region] = file

		return nil
	})

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, err
		}

		return nil, fmt.Errorf("%w: %w", errUsage, err)
	}

	switch {
	case fs.NArg() != 0:
		return nil, fmt.Errorf("%w: origin check takes no arguments, got %d", errUsage, fs.NArg())
	case f.to == "":
		return nil, fmt.Errorf("%w: origin check needs -to", errUsage)
	case f.tokens[f.to] == "":
		return nil, fmt.Errorf("%w: origin check needs -region-token %s=<file>", errUsage, f.to)
	}

	return f, nil
}

// regionAPI returns the client of region, configured as federation.NewAPI
// configures it but for the region of every request and, when token is not
// empty, the token.
func regionAPI(region, token string) (*federation.Client, error) {
	cfg := api.DefaultConfig()
	cfg.Region = region

	if token != "" {
		cfg.SecretID = token
	}

	client, err := federation.NewClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("region %s: %w", region, err)
	}

	return client, nil
}

// runStatus prints the state of the federation and the configuration
// binding, of the region of -region when given.
func runStatus(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	region, err := parseStatus(args, stderr)
	if err != nil {
		return err
	}

	var fed *federation.Client

	if region == "" {
		fed, err = federation.NewAPI()
	} else {
		fed, err = regionAPI(region, "")
	}

	if err != nil {
		return err
	}

	return federation.Status(ctx, fed, stdout)
}

// runHistory prints the history of the versions.
func runHistory(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if err := parseNoArgs("history", args, stderr); err != nil {
		return err
	}

	fed, err := federation.NewAPI()
	if err != nil {
		return err
	}

	return federation.History(ctx, fed, stdout)
}

// errWarning is returned by origin check when it printed a warning; the
// exit code is 1 and nothing more is printed.
var errWarning = errors.New("origin check warned")

// runOrigin runs the subcommands of origin: only check.
func runOrigin(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "check" {
		return fmt.Errorf("%w: origin takes the subcommand check", errUsage)
	}

	f, err := parseOriginCheck(args[1:], stderr)
	if err != nil {
		return err
	}

	apis := make(map[string]federation.FederationAPI, len(f.tokens))

	for region, file := range f.tokens {
		data, err := os.ReadFile(file)
		if err != nil {
			return fmt.Errorf("the token of region %s: %w", region, err)
		}

		token := strings.TrimSpace(string(data))
		if token == "" {
			return fmt.Errorf("the token file of region %s is empty", region)
		}

		apis[region], err = regionAPI(region, token)
		if err != nil {
			return err
		}
	}

	warn, err := federation.OriginCheck(ctx, f.to, apis, stdout)
	if err != nil {
		return err
	}

	if warn {
		return errWarning
	}

	return nil
}

// runPublish publishes the stack of the command line and prints the
// pointer written, and the warnings of the servers on stderr.
func runPublish(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f, err := parsePublish(args, stderr)
	if err != nil {
		return err
	}

	keyPEM, err := os.ReadFile(f.key)
	if err != nil {
		return fmt.Errorf("the signing key: %w", err)
	}

	fed, err := federation.NewAPI()
	if err != nil {
		return err
	}

	fetcher, err := newFetcher()
	if err != nil {
		return err
	}

	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	eng, err := federation.NewEngine(logger, fetcher)
	if err != nil {
		return err
	}

	defer func() { _ = eng.Close() }()

	p := &federation.Publisher{Engine: eng, API: fed}

	resp, err := p.Publish(ctx, federation.PublishOptions{
		Dir:          f.dir,
		KeyPEM:       keyPEM,
		KeyPassword:  []byte(os.Getenv(keyPasswordEnv)),
		Message:      f.message,
		AllowedKinds: f.allowedKinds,
		VendorOut:    f.vendorOut,
		Lineage:      f.lineage,
	})
	if err != nil {
		return err
	}

	ptr := resp.Pointer
	if _, err := fmt.Fprintf(stdout, "Published %d.%d\n  digest %s\n  object %s\n", ptr.Epoch, ptr.Version, ptr.Digest, ptr.Object); err != nil {
		return err
	}

	for _, w := range resp.Warnings {
		if _, err := fmt.Fprintf(stderr, "warning: %s\n", w); err != nil {
			return err
		}
	}

	return nil
}

// newFetcher returns the fetcher of the modules and parts of sources, as
// the rigger command has it: its cache in RIGGER_CACHE_DIR (else rigger in
// the cache directory of the user), the global registry of
// RIGGER_GLOBAL_REGISTRY, and the keys of the ssh agent for a repository
// over ssh.
func newFetcher() (*fetch.Fetcher, error) {
	dir := os.Getenv(cacheDirEnv)
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return nil, fmt.Errorf("the cache of the modules: %w", err)
		}

		dir = filepath.Join(base, "rigger")
	}

	f := fetch.New(dir)
	f.SetCredentials(func(_ context.Context, repository string) (*fetch.Credentials, error) {
		if fetch.SSHRepository(repository) {
			return &fetch.Credentials{SSHAgent: true}, nil
		}

		return nil, nil
	})

	if global := os.Getenv(globalRegistryEnv); global != "" {
		f.SetGlobalRegistry(global)
	}

	return f, nil
}
