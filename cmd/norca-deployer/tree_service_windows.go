//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// runService runs the watcher: under the service manager when the process
// is a Windows service, until a stop or a shutdown; else until Ctrl+C.
func runService(name string, run func(ctx context.Context) error) error {
	isService, err := svc.IsWindowsService()
	if err != nil {
		return fmt.Errorf("is this a Windows service: %w", err)
	}
	if !isService {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return run(ctx)
	}
	h := &watchService{run: run}
	if err := svc.Run(name, h); err != nil {
		return err
	}
	return h.err
}

// watchService is the handler of the service manager's requests.
type watchService struct {
	run func(ctx context.Context) error
	err error
}

// Execute runs the watcher and stops it on a stop or a shutdown request.
func (w *watchService) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown
	status <- svc.Status{State: svc.StartPending}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.run(ctx) }()
	status <- svc.Status{State: svc.Running, Accepts: accepted}

	for {
		select {
		case err := <-done:
			w.err = err
			if err != nil {
				// A specific exit code makes the recovery actions restart it.
				return true, 1
			}
			return false, 0
		case req := <-requests:
			switch req.Cmd {
			case svc.Interrogate:
				status <- req.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending, WaitHint: 45000}
				cancel()
				w.err = <-done
				return false, 0
			}
		}
	}
}

func installService(cmd *cobra.Command, s *serviceSpec) error {
	if s.EnvFile != "" {
		return usageError{errors.New("--env-file is for systemd: on Windows the startup configuration names its tokens with token_file, and --service-secret-key-file the master key")}
	}
	if _, err := os.Stat(s.Config); err != nil {
		return fmt.Errorf("--config: %w", err)
	}
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("the service manager (run as an administrator): %w", err)
	}
	defer func() { _ = m.Disconnect() }()

	if existing, err := m.OpenService(s.Name); err == nil {
		_ = existing.Close()
		return fmt.Errorf("the service %s exists: tree service uninstall --name %s first", s.Name, s.Name)
	}

	args := append(s.watchArgs(), "--service-name", s.Name)
	service, err := m.CreateService(s.Name, s.Binary, mgr.Config{
		DisplayName:      "Norca tree watch (" + s.Name + ")",
		Description:      "Keeps a Norca platform on a tree in Git (norca-deployer tree watch).",
		StartType:        mgr.StartAutomatic,
		DelayedAutoStart: true,
		ServiceStartName: s.User,
	}, args...)
	if err != nil {
		return fmt.Errorf("create the service %s: %w", s.Name, err)
	}
	defer service.Close()

	// Restart after a failure: after 5 s, 30 s, then every minute.
	actions := []mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
		{Type: mgr.ServiceRestart, Delay: time.Minute},
	}
	if err := service.SetRecoveryActions(actions, uint32((24 * time.Hour).Seconds())); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "[WARN] the recovery actions of %s: %v\n", s.Name, err)
	}
	if err := setServiceEnvironment(s.Name, []string{experimentalEnv + "=tree"}); err != nil {
		_ = service.Delete()
		return fmt.Errorf("the environment of the service %s: %w", s.Name, err)
	}

	w := cmd.OutOrStdout()
	fmt.Fprintf(w, "Installed %s (automatic start, delayed; not started).\n", s.Name)
	fmt.Fprintf(w, "First see what it would do:  %s tree watch --config %s --mode plan-only\n", s.Binary, s.Config)
	fmt.Fprintf(w, "Then start it:               sc.exe start %s\n", s.Name)
	return nil
}

// setServiceEnvironment sets the environment variables of a service (the
// Environment value of its key, which the service manager reads).
func setServiceEnvironment(name string, env []string) error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\`+name, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	return k.SetStringsValue("Environment", env)
}

func uninstallService(cmd *cobra.Command, name string) error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("the service manager (run as an administrator): %w", err)
	}
	defer func() { _ = m.Disconnect() }()
	s, err := m.OpenService(name)
	if err != nil {
		return fmt.Errorf("the service %s: %w", name, err)
	}
	defer s.Close()

	if st, err := s.Query(); err == nil && st.State != svc.Stopped {
		if _, err := s.Control(svc.Stop); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "[WARN] stop %s: %v\n", name, err)
		}
		for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
			if st, err := s.Query(); err != nil || st.State == svc.Stopped {
				break
			}
		}
	}
	if err := s.Delete(); err != nil {
		return fmt.Errorf("delete the service %s: %w", name, err)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Stopped and removed %s.\n", name)
	return nil
}

func serviceStatus(cmd *cobra.Command, name string) error {
	// Read rights only, so that the status needs no administrator.
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return fmt.Errorf("the service manager: %w", err)
	}
	defer func() { _ = windows.CloseServiceHandle(scm) }()
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	h, err := windows.OpenService(scm, namePtr, windows.SERVICE_QUERY_STATUS|windows.SERVICE_QUERY_CONFIG)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		fmt.Fprintf(cmd.OutOrStdout(), "%s: not-found\n", name)
		return nil
	}
	if err != nil {
		return fmt.Errorf("the service %s: %w", name, err)
	}
	s := &mgr.Service{Name: name, Handle: h}
	defer s.Close()
	cfg, err := s.Config()
	if err != nil {
		return err
	}
	st, err := s.Query()
	if err != nil {
		return err
	}
	start := map[uint32]string{mgr.StartAutomatic: "automatic", mgr.StartManual: "manual", mgr.StartDisabled: "disabled"}[cfg.StartType]
	state := map[svc.State]string{
		svc.Stopped: "stopped", svc.StartPending: "starting", svc.StopPending: "stopping", svc.Running: "running",
		svc.ContinuePending: "continuing", svc.PausePending: "pausing", svc.Paused: "paused",
	}[st.State]
	fmt.Fprintf(cmd.OutOrStdout(), "%s: %s, %s\n", name, start, state)
	return nil
}
