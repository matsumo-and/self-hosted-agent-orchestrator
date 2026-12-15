// Command orchestrator runs the self-hosted AI agent orchestrator API server.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/api"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/backup"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/config"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/events"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/github"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/gitwt"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/issues"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/procutil"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/retention"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/runtime"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/runtime/claudecode"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/schedule"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/scheduler"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/worker"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("orchestrator exited with error", "err", err)
		os.Exit(1)
	}
}

func run() error {
	// Settings may come from a private env file (the launchd job points at it),
	// so the API token never has to sit in the plist.
	envFile, required := os.Getenv("ORCH_ENV_FILE"), true
	if envFile == "" {
		envFile, required = config.DefaultEnvFile(), false
	}
	if err := config.ApplyEnvFile(envFile, required); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	for _, d := range []string{cfg.DataDir(), cfg.LogsDir(), cfg.WorktreesDir(), cfg.BackupsDir()} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return err
		}
	}
	// One orchestrator per ORCH_HOME: two would adopt and supervise the same
	// agents (e.g. `make run` next to the launchd job, or overlapping restarts).
	unlock, err := procutil.Lock(filepath.Join(cfg.DataDir(), "orchestrator.lock"))
	if err != nil {
		return fmt.Errorf("another orchestrator is running on %s: %w", cfg.Home, err)
	}
	defer unlock()
	if host, _, err := net.SplitHostPort(cfg.Listen); err == nil && host != "127.0.0.1" && host != "localhost" && host != "::1" {
		slog.Warn("listening on a non-loopback address; expose the API only through tailscale serve", "addr", cfg.Listen)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	bus := events.NewBus()
	st, err := store.Open(ctx, cfg.DBPath(), bus)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() { _ = st.Close() }()

	// A limit changed from the UI overrides ORCH_MAX_WORKERS across restarts.
	if v, ok, err := st.GetSetting(ctx, store.SettingMaxWorkers); err != nil {
		return fmt.Errorf("read settings: %w", err)
	} else if ok {
		if n, perr := strconv.Atoi(v); perr == nil && n >= 1 && n <= config.MaxWorkersLimit {
			if n != cfg.MaxWorkers {
				slog.Info("using the concurrency limit set from the UI instead of ORCH_MAX_WORKERS", "max_workers", n, "env", cfg.MaxWorkers)
			}
			cfg.MaxWorkers = n
		} else {
			slog.Warn("ignoring invalid stored concurrency limit; using ORCH_MAX_WORKERS", "stored", v, "env", cfg.MaxWorkers)
		}
	}

	wt, err := gitwt.New(cfg.WorktreesDir())
	if err != nil {
		return err
	}
	var sched *scheduler.Scheduler
	mgr := worker.NewManager(worker.Config{
		Store: st, Worktrees: wt, LogsDir: cfg.LogsDir(), MaxWorkers: cfg.MaxWorkers,
		Runtimes:   []runtime.Runtime{claudecode.New(cfg.ClaudeBin, cfg.ClaudeModel, cfg.ClaudeAllowedTools)},
		OnSlotFree: func() { sched.Wake() },
		GHBin:      cfg.GHBin,
		// Under launchd a restart (upgrade, crash) should not kill agents: the
		// next start adopts them.
		DetachOnShutdown: cfg.DetachOnShutdown,
	})
	// The scheduler must exist before Recover: adopted workers can finish (and
	// call OnSlotFree) immediately. Wake only buffers until Run starts.
	sched = scheduler.New(st, mgr, 5*time.Second, nil)
	if err := mgr.Recover(ctx); err != nil {
		// Workers adopted before the error must not outlive the store.
		sctx, cancel := context.WithTimeout(context.Background(), worker.DefaultStopGrace+20*time.Second)
		_ = mgr.Shutdown(sctx)
		cancel()
		return fmt.Errorf("recover: %w", err)
	}

	// Request contexts derive from reqCtx so long-lived SSE handlers end when
	// shutdown starts; http.Server.Shutdown alone waits for them indefinitely.
	reqCtx, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	srv := &http.Server{
		Addr:        cfg.Listen,
		BaseContext: func(net.Listener) context.Context { return reqCtx },
		Handler: api.New(api.Options{
			Store: st, Bus: bus, Workers: mgr, Wake: sched.Wake,
			Token: cfg.APIToken, CookieSecure: cfg.CookieSecure, AllowedOrigins: cfg.AllowedOrigins, TailscaleUsers: cfg.TailscaleUsers, MaxWorkersLimit: config.MaxWorkersLimit,
			AllowedRoots: cfg.AllowedRepoRoot, Version: version,
			Defaults: api.Defaults{Runtime: claudecode.Name, Timeout: cfg.DefaultTimeout, BudgetUSD: cfg.DefaultBudgetUSD, MaxIterations: cfg.DefaultMaxIterate, Research: cfg.DefaultResearch},
		}),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: SSE responses are long-lived.
	}

	schedDone := make(chan struct{})
	go func() { sched.Run(ctx); close(schedDone) }()
	sweeper := &retention.Sweeper{Store: st, LogsDir: cfg.LogsDir(), Keep: cfg.LogRetention}
	sweepDone := make(chan struct{})
	go func() { sweeper.Run(ctx, 24*time.Hour); close(sweepDone) }()
	backups := &backup.Runner{Store: st, Dir: cfg.BackupsDir(), Keep: cfg.BackupKeep, Log: slog.Default()}
	backupDone := make(chan struct{})
	go func() { backups.Run(ctx, time.Hour); close(backupDone) }()
	schedules := &schedule.Runner{Store: st, Runtime: claudecode.Name, Wake: sched.Wake, Log: slog.Default()}
	schedulesDone := make(chan struct{})
	go func() { schedules.Run(ctx, 30*time.Second); close(schedulesDone) }()
	issuePoller := &issues.Poller{Store: st, Issues: github.CLI{Path: cfg.GHBin, Env: worker.GHEnv()}, Wake: sched.Wake, Log: slog.Default(),
		Defaults: issues.Defaults{Runtime: claudecode.Name, Timeout: cfg.DefaultTimeout, BudgetUSD: cfg.DefaultBudgetUSD,
			MaxIterations: cfg.DefaultMaxIterate, Research: cfg.DefaultResearch}}
	issuesDone := make(chan struct{})
	go func() { issuePoller.Run(ctx, 2*time.Minute); close(issuesDone) }()

	errCh := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", cfg.Listen, "home", cfg.Home, "max_workers", cfg.MaxWorkers, "log_retention", cfg.LogRetention, "shutdown_detach", cfg.DetachOnShutdown, "tailscale_users", len(cfg.TailscaleUsers), "backup_keep", cfg.BackupKeep, "version", version)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err = <-errCh:
		stop()
	case <-ctx.Done():
	}
	slog.Info("shutting down")
	<-schedDone
	<-sweepDone
	<-backupDone
	<-schedulesDone
	<-issuesDone

	// Stop the HTTP server (ending SSE streams), then the workers, each with its
	// own deadline so a slow client cannot eat the workers' time to record state.
	cancelRequests()
	httpCtx, cancelHTTP := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelHTTP()
	if herr := srv.Shutdown(httpCtx); herr != nil {
		slog.Warn("http shutdown incomplete", "err", herr)
	}
	// Workers need the stop grace (SIGTERM -> SIGKILL) plus time to write the outcome.
	workerCtx, cancelWorkers := context.WithTimeout(context.Background(), worker.DefaultStopGrace+20*time.Second)
	defer cancelWorkers()
	if werr := mgr.Shutdown(workerCtx); werr != nil {
		slog.Error("worker shutdown incomplete", "err", werr)
	}
	return err
}
