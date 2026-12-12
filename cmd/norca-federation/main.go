// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Command norca-federation publishes the configuration package of a
// federation of Norca regions (package federation).
//
//	norca-federation publish <dir> -key <file> [-message <text>] [-allowed-kind <k>]... [-vendor-out <dir>]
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
  norca-federation publish <dir> -key <file> [-message <text>] [-allowed-kind <k>]... [-vendor-out <dir>]
  norca-federation version

publish vendors the stack of <dir>, checks it as a configuration package
without values and with each regions/<region>.vars.hcl, signs it for the next
version of the federation, and publishes it in the origin region.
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
