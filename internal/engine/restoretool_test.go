// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/artifacts"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// fakeNorcaEnv makes the test program a norca program, which does what its value says.
const fakeNorcaEnv = "FAKE_NORCA"

// fakeNorca is the main function of that program.
func fakeNorca(does string) int {
	mode, value, _ := strings.Cut(does, "=")
	note := func(name string) {
		if err := os.WriteFile(filepath.Join(value, name), nil, 0o600); err != nil {
			panic(err)
		}
	}
	switch mode {
	case "version":
		for _, e := range os.Environ() {
			if strings.HasPrefix(e, "AWS_") || strings.HasPrefix(e, "MINIO_") {
				fmt.Println("it got", e)
				return 1
			}
		}
		fmt.Printf("Norca %s\nBuildDate 2026-12-01\nRevision abc\n", value)
	case "env":
		for _, e := range os.Environ() {
			if strings.HasPrefix(e, "NORCA_") || strings.HasPrefix(e, "AWS_") {
				fmt.Println(e)
			}
		}
		fmt.Println("args", os.Args[1:])
	case "fail":
		fmt.Println("a part of the answer", os.Getenv("NORCA_TOKEN"))
		fmt.Fprintf(os.Stderr, "Error: refused for %s with %s\n", os.Getenv("NORCA_TOKEN"),
			strings.Join(storeLogin(), " and "))
		return 2
	case "warn":
		fmt.Println("the answer")
		fmt.Fprintf(os.Stderr, "The first warning, with %s\r\n\nThe second one: https://user:%s@example.com/x\x1b[2J\n", os.Getenv("NORCA_TOKEN"), "pass-of-a-login")
	case "clean", "deaf", "done":
		// It goes on for a while after an interrupt, as a copy does that removes its files.
		interrupts := make(chan os.Signal, 1)
		signal.Notify(interrupts, os.Interrupt, terminate)
		note("started")
		<-interrupts
		note("interrupted")
		if mode == "deaf" {
			time.Sleep(time.Minute)
		}
		if mode == "clean" {
			return 1
		}
	}
	return 0
}

// storeLogin are the secrets of the login in the environment.
func storeLogin() []string {
	var res []string
	for _, name := range storeSecrets {
		res = append(res, os.Getenv(name))
	}
	return res
}

// thisProgram is the test program, as the norca program that does something.
func thisProgram(t *testing.T, does string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeNorcaEnv, does)
	return exe
}

// norcaOnPath puts the test program on the PATH, and nothing else.
func norcaOnPath(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "norca")
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	if err := os.Link(exe, path); err != nil {
		in, err := os.ReadFile(exe)
		if err == nil {
			err = os.WriteFile(path, in, 0o700)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	return path
}

// toolRunner is a runner whose release comes from a server of the test, or from the source.
func toolRunner(t *testing.T, source string) *Runner {
	t.Helper()
	plan := loadPlan(t, readOnlyPlan)
	name := "norca_0.2.0_" + runtime.GOOS + "_" + runtime.GOARCH
	archive := filepath.Join(t.TempDir(), "release")
	files := []string{name + ".tar.gz", name + "_musl.tar.gz"}
	if runtime.GOOS == "windows" {
		files = []string{name + ".zip"}
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.Create("norca.exe")
		if err == nil {
			_, err = io.WriteString(w, "fake norca binary\n")
		}
		if err := errors.Join(err, zw.Close(), os.WriteFile(archive, buf.Bytes(), 0o600)); err != nil {
			t.Fatal(err)
		}
	} else {
		writeTarGz(t, archive, "fake norca binary\n", "norca")
	}
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "_SHA256SUMS") {
			for _, f := range files {
				fmt.Fprintf(w, "%s  %s\n", equivDigest(data), f)
			}
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	plan.Release = config.ReleaseConfig{Version: "v0.2.0", Source: cmp.Or(source, config.ReleaseCustomURL), DownloadBaseURL: srv.URL}
	r := NewRunner(plan, nil)
	r.artifacts = artifacts.NewResolver(plan, t.TempDir())
	r.artifacts.SetLog(io.Discard)
	return r
}

func TestNorcaTool(t *testing.T) {
	// A program that nobody checked yet does not get the login to the store of the backups.
	for _, name := range append([]string{"AWS_ACCESS_KEY_ID", "MINIO_ACCESS_KEY"}, storeSecrets...) {
		t.Setenv(name, "of the store")
	}
	const other = " is Norca v0.1.0, and the plan has v0.2.0"
	tests := []struct {
		name   string
		source string // "" is a release that is downloaded
		flag   bool
		onPath bool
		says   string // the version of the program of the flag or the PATH
		// want is "flag", "path", "release" or the text of an error.
		want  string
		notes string
	}{
		{name: "the flag", flag: true, onPath: true, says: "v0.2.0", want: "flag"},
		{name: "the flag, a build with more in its version", flag: true, says: "v0.2.0-rc1", want: "is Norca v0.2.0-rc1, and the plan has v0.2.0"},
		{name: "the flag, another version", flag: true, says: "v0.1.0", want: other},
		{name: "the flag, another program", flag: true, says: "", want: "is not the norca program"},
		{name: "the PATH", onPath: true, says: "v0.2.0", want: "path"},
		{name: "the PATH, another version", onPath: true, says: "v0.1.0", want: "release", notes: other},
		{name: "nothing on the PATH", want: "release"},
		{name: "a package of the nodes", source: config.ReleaseHostPackage, onPath: true, says: "v0.2.0", want: "--norca-binary"},
		{name: "a local file", source: config.ReleaseLocalPath, onPath: true, says: "v0.2.0", want: "--norca-binary"},
		{name: "a package of the nodes and the flag", source: config.ReleaseHostPackage, flag: true, says: "v0.7.0", want: "flag"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.want == "release" && runtime.GOOS != "linux" && runtime.GOOS != "windows" {
				t.Skip("there is no release for this system")
			}
			r := toolRunner(t, tt.source)
			exe, flag := thisProgram(t, "version="+tt.says), ""
			t.Setenv("PATH", t.TempDir())
			if tt.onPath {
				onPath := norcaOnPath(t)
				if tt.want == "path" {
					exe = onPath
				}
			}
			if tt.flag {
				flag = exe
			}
			var path string
			var err error
			out := captureStdout(t, func() { path, err = r.norcaTool(t.Context(), flag) })
			switch tt.want {
			case "flag", "path":
				if err != nil || path != exe {
					t.Errorf("got %q, %v, want %q", path, err, exe)
				}
			case "release":
				if err != nil {
					t.Fatal(err)
				}
				if data, err := os.ReadFile(path); err != nil || string(data) != "fake norca binary\n" || !filepath.IsAbs(path) {
					t.Errorf("%s: %q, %v", path, data, err)
				}
			default:
				if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "--norca-binary") {
					t.Errorf("got %v, want %q", err, tt.want)
				}
			}
			if !strings.Contains(out, tt.notes) || tt.notes == "" && strings.Contains(out, "is not used") {
				t.Errorf("printed %q", out)
			}
			// The operator sees which program gets the identity and the token.
			if used := "The norca program of this machine: " + path + "\n"; err == nil && !strings.Contains(out, used) {
				t.Errorf("printed %q, want %q", out, used)
			}
		})
	}
}

// The release that cannot be had: the operator can give the program.
func TestNorcaTool_NoRelease(t *testing.T) {
	r := toolRunner(t, "")
	r.plan.Release.DownloadBaseURL += "\x7f"
	t.Setenv("PATH", t.TempDir())
	if _, err := r.norcaTool(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "--norca-binary") {
		t.Errorf("got %v", err)
	}
	if _, err := r.norcaTool(t.Context(), filepath.Join(t.TempDir(), "none")); err == nil || !strings.Contains(err.Error(), "--norca-binary") {
		t.Errorf("a file that is not there: %v", err)
	}
}

// A name of the directory of the operator, which a program that starts elsewhere would not find.
func TestNorcaTool_RelativePath(t *testing.T) {
	r := toolRunner(t, "")
	thisProgram(t, "version=v0.2.0")
	onPath := norcaOnPath(t)
	t.Chdir(filepath.Dir(onPath))
	if path, err := r.norcaTool(t.Context(), filepath.Base(onPath)); err != nil || !filepath.IsAbs(path) || filepath.Base(path) != filepath.Base(onPath) {
		t.Errorf("got %q, %v", path, err)
	}
}

// The environment of the operator is that of another cluster, or switches the check of the
// certificate off. The login to the store of the backups comes from there.
func TestRunTool_Environment(t *testing.T) {
	t.Setenv("NORCA_SKIP_VERIFY", "true")
	t.Setenv("NORCA_TOKEN", "of-the-operator")
	t.Setenv("NORCA_ADDR", "https://other:4646")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "s3-secret-value")
	r := toolRunner(t, "")
	exe := thisProgram(t, "env")
	out, _, err := r.runTool(t.Context(), exe, toolAccess{}, "operator", "x")
	if err != nil || strings.Contains(out, "NORCA_") || !strings.Contains(out, "AWS_SECRET_ACCESS_KEY="+mark) || !strings.Contains(out, "args [operator x]") {
		t.Errorf("without a cluster: %v\n%s", err, out)
	}

	out, _, err = r.runTool(t.Context(), exe, toolAccess{Addr: "https://127.0.0.1:1", Token: "our-token-value", Region: "eu", CACert: "/ca.pem",
		ClientCert: "/c.pem", ClientKey: "/k.pem", ServerName: "server.eu.norca"}, "operator", "x")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"NORCA_ADDR=https://127.0.0.1:1", "NORCA_CACERT=/ca.pem", "NORCA_CLIENT_CERT=/c.pem", "NORCA_CLIENT_KEY=/k.pem",
		"NORCA_REGION=eu", "NORCA_TLS_SERVER_NAME=server.eu.norca", "NORCA_TOKEN=" + mark}
	got := slices.DeleteFunc(strings.Split(strings.ReplaceAll(out, "\r", ""), "\n"), func(l string) bool { return !strings.HasPrefix(l, "NORCA_") })
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestRunTool_Secrets(t *testing.T) {
	// The names that the norca program reads its login from.
	names := []string{"AWS_CONTAINER_AUTHORIZATION_TOKEN", "AWS_SECRET_ACCESS_KEY", "AWS_SECRET_KEY", "AWS_SESSION_TOKEN", "MINIO_ROOT_PASSWORD", "MINIO_SECRET_KEY"}
	if got := slices.Sorted(slices.Values(storeSecrets)); !slices.Equal(got, names) {
		t.Errorf("the secrets are %v, want %v", got, names)
	}
	values := []string{"our-token-value"}
	for i, name := range names {
		values = append(values, fmt.Sprintf("secret-number-%d-of-s3", i))
		t.Setenv(name, values[i+1])
	}
	r := toolRunner(t, "")
	exe := thisProgram(t, "fail")
	acc := toolAccess{Token: "our-token-value"}
	out, _, err := r.runTool(t.Context(), exe, acc, "operator", "backup", "-from", "s3://bucket")
	if err == nil || !strings.Contains(err.Error(), "norca operator backup: ") || !strings.Contains(err.Error(), "Error: refused for <not shown> with <not shown>"+strings.Repeat(" and <not shown>", len(names)-1)) {
		t.Errorf("got %v", err)
	}
	if !strings.Contains(out, "a part of the answer") || strings.Contains(out, "Error") {
		t.Errorf("the output is that of the program without its errors: %q", out)
	}
	for _, secret := range values {
		if all := out + err.Error(); strings.Contains(all, secret) {
			t.Errorf("a secret is shown: %s", all)
		}
	}

	// Everybody on the machine sees the arguments of a program.
	t.Setenv(fakeNorcaEnv, "env")
	for _, secret := range values {
		out, _, err := r.runTool(t.Context(), exe, acc, "operator", "-token="+secret)
		if err == nil || out != "" || strings.Contains(err.Error(), secret) {
			t.Errorf("a secret in an argument: %q, %v", out, err)
		}
	}
}

// A program that succeeds says on its standard error what did not work.
func TestRunTool_Warnings(t *testing.T) {
	r := toolRunner(t, "")
	out, warnings, err := r.runTool(t.Context(), thisProgram(t, "warn"), toolAccess{Token: "our-token-value"}, "operator", "x")
	if err != nil || strings.TrimSpace(out) != "the answer" || len(warnings) != 2 {
		t.Fatalf("%q, %q, %v", out, warnings, err)
	}
	if warnings[0] != "The first warning, with "+notShown || !strings.HasPrefix(warnings[1], "The second one: ") {
		t.Errorf("got %q", warnings)
	}
	for _, not := range []string{"our-token-value", "pass-of-a-login", "\x1b", "\r"} {
		if strings.Contains(strings.Join(warnings, "\n"), not) {
			t.Errorf("the warnings have %q: %q", not, warnings)
		}
	}
	if _, warnings, _ := r.runTool(t.Context(), thisProgram(t, "fail"), toolAccess{}, "operator", "x"); warnings != nil {
		t.Errorf("the text of an error is there twice: %q", warnings)
	}
}

// waitFor waits for a file of the fake program.
func waitFor(t *testing.T, path string) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
	}
	t.Errorf("no %s", path)
}

// The first interrupt lets the program clean up, and the second one ends it.
func TestRunTool_Interrupt(t *testing.T) {
	tests := []struct {
		name, does string
		abort      bool
		patience   time.Duration
		done       bool
	}{
		{name: "it cleans up", does: "clean", patience: time.Minute},
		{name: "it was done", does: "done", patience: time.Minute, done: true},
		{name: "it does not listen", does: "deaf", patience: 100 * time.Millisecond},
		{name: "the second interrupt", does: "deaf", patience: time.Minute, abort: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func(d time.Duration) { toolPatience = d }(toolPatience)
			toolPatience = tt.patience
			r := toolRunner(t, "")
			abort, second := context.WithCancel(t.Context())
			defer second()
			r.Abort = abort
			dir := t.TempDir()
			exe := thisProgram(t, tt.does+"="+dir)
			ctx, first := context.WithCancel(t.Context())
			defer first()
			go func() {
				waitFor(t, filepath.Join(dir, "started"))
				first()
				if tt.abort {
					waitFor(t, filepath.Join(dir, "interrupted"))
					second()
				}
			}()
			start := time.Now()
			_, _, err := r.runTool(ctx, exe, toolAccess{}, "operator", "backup")
			if took := time.Since(start); took > 30*time.Second {
				t.Errorf("it took %s", took)
			}
			waitFor(t, filepath.Join(dir, "interrupted"))
			if tt.done {
				if err != nil {
					t.Errorf("the work is done: %v", err)
				}
				return
			}
			if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "norca operator backup") {
				t.Errorf("got %v", err)
			}
		})
	}
	t.Run("before the start", func(t *testing.T) {
		r := toolRunner(t, "")
		ctx, end := context.WithCancel(t.Context())
		end()
		if _, _, err := r.runTool(ctx, thisProgram(t, "env"), toolAccess{}, "version"); !errors.Is(err, context.Canceled) {
			t.Errorf("got %v", err)
		}
	})
}
