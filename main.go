// Command venture-loop serves the action gateway: the one place AI agents ask
// to change anything, decided by policy and recorded in an append-only ledger.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dlddu/venture-loop/internal/approvals"
	"github.com/dlddu/venture-loop/internal/dev"
	"github.com/dlddu/venture-loop/internal/gateway"
	"github.com/dlddu/venture-loop/internal/github"
	"github.com/dlddu/venture-loop/internal/instructions"
	"github.com/dlddu/venture-loop/internal/kube"
	"github.com/dlddu/venture-loop/internal/ledger"
	"github.com/dlddu/venture-loop/internal/metrics"
	"github.com/dlddu/venture-loop/internal/notify"
	"github.com/dlddu/venture-loop/internal/polar"
	"github.com/dlddu/venture-loop/internal/questions"
	"github.com/dlddu/venture-loop/internal/report"
	"github.com/dlddu/venture-loop/internal/runs"
	"github.com/dlddu/venture-loop/internal/server"
	"github.com/dlddu/venture-loop/internal/settle"
	"github.com/dlddu/venture-loop/internal/smoke"
	"github.com/dlddu/venture-loop/internal/snapshot"
	"github.com/dlddu/venture-loop/policy"
)

// version is set at build time with -ldflags "-X main.version=<sha>".
var version = "dev"

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	// venture-loop snapshot <ledger> <out>: the daily CronJob's first step.
	if len(os.Args) == 4 && os.Args[1] == "snapshot" {
		r, err := snapshot.Take(os.Args[2], os.Args[3])
		if err != nil {
			slog.Error("snapshot", "error", err)
			os.Exit(1)
		}
		json.NewEncoder(os.Stdout).Encode(r)
		return
	}
	if err := run(); err != nil {
		slog.Error("exit", "error", err)
		os.Exit(1)
	}
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func run() error {
	p, err := policy.Load()
	if err != nil {
		return err
	}
	l, err := ledger.Open(filepath.Join(env("DATA_DIR", "/data"), "ledger.jsonl"))
	if err != nil {
		return err
	}
	defer l.Close()

	var notifier gateway.Notifier = gateway.LogNotifier{}
	if url := os.Getenv("POCKET_AIDE_URL"); url != "" {
		notifier = notify.Notifier{Client: notify.NewPocketAide(url, os.Getenv("POCKET_AIDE_TOKEN_FILE")), ApprovalsURL: os.Getenv("APPROVALS_URL")}
		slog.Info("push notifications go to PocketAide", "url", url)
	} else {
		slog.Warn("POCKET_AIDE_URL is empty: approval requests are only logged")
	}

	forced := os.Getenv("WRITES_FORCE_DISABLED") == "true"
	gw, err := gateway.New(p, l, notifier, forced)
	if err != nil {
		return err
	}

	// Polar product actions. The API defaults to the sandbox: selling for real
	// is a change of POLAR_API_URL in Git, which a person merges.
	polarURL := os.Getenv("POLAR_API_URL")
	if polarURL == "" {
		polarURL = polar.Sandbox
	}
	polarToken := secretFrom("POLAR_ACCESS_TOKEN")
	// Requests the policy sends to a person become PocketAide approvals; the
	// gateway polls for the answer and runs approved requests.
	if paURL := os.Getenv("POCKET_AIDE_URL"); paURL != "" {
		gw.SetApprover(notify.Approver{Client: notify.NewPocketAide(paURL, os.Getenv("POCKET_AIDE_TOKEN_FILE")), Timeout: 24 * time.Hour})
	}
	// experiment.pause: needs the pod's service account (RBAC from the experiments platform).
	kc, kerr := kube.InCluster()
	if kerr != nil {
		slog.Warn("experiment.pause has no cluster access", "error", kerr)
		kc = nil
	}
	kube.Register(gw, kc)
	// experiment.pr: the GitHub App writes only under experiments/<name>/ of
	// the experiments repo; that repo's checks decide whether it merges.
	ghApp := &github.App{
		AppID: secretFrom("GITHUB_APP_ID"), InstallationID: secretFrom("GITHUB_APP_INSTALLATION_ID"),
		PrivateKey: secretFrom("GITHUB_APP_PRIVATE_KEY"),
		Repo:       env("EXPERIMENTS_REPO", "dlddu/venture-experiments"),
		HTTP:       &http.Client{Timeout: 20 * time.Second},
	}
	github.Register(gw, ghApp)
	// experiment.delete: after a person approves on the approval page, the same
	// App opens the removal PR with the approval status the repository requires.
	github.RegisterDelete(gw, ghApp)
	slog.Info("experiment.pr", "repo", ghApp.Repo, "app_configured", ghApp.Configured())
	polar.Register(gw, &polar.Client{BaseURL: polarURL, Token: polarToken, HTTP: &http.Client{Timeout: 20 * time.Second}}, polar.LoadProducts(gw.Results()))
	slog.Info("polar actions", "api", polarURL, "token_configured", polarToken() != "")

	tokens, err := server.ParseAgentTokens(os.Getenv("AGENT_TOKENS"))
	if err != nil {
		return err
	}
	cfg := server.Config{
		AgentTokens:  tokens,
		AuthDisabled: os.Getenv("MCP_AUTH_DISABLED") == "true",
		AdminToken:   os.Getenv("ADMIN_TOKEN"),
		Version:      version,
		// Polar order webhooks. Empty keeps the receiver off (503).
		PolarWebhookSecret: secretFrom("POLAR_WEBHOOK_SECRET"),
	}
	if cfg.AuthDisabled {
		slog.Warn("MCP_AUTH_DISABLED is set: any caller is accepted as anonymous")
	} else {
		slog.Info("agents", "issued", len(gw.Agents()), "from_env", len(tokens))
		// Agent runs get a token per run (internal/runs); others are issued at POST /admin/agents.
	}
	if cfg.AdminToken == "" {
		slog.Warn("ADMIN_TOKEN is empty: /admin/writes is off")
	}
	if cfg.PolarWebhookSecret() == "" {
		slog.Warn("POLAR_WEBHOOK_SECRET is empty for now: /webhooks/polar answers 503 until it is set")
	}
	st := gw.Status()
	slog.Info("starting", "version", version, "writes_enabled", st.WritesEnabled, "forced_disabled", st.ForcedDisabled,
		"actions", len(st.Actions), "ledger_entries", len(l.Entries()))

	// Agent runs: Jobs on a schedule, within the usage budget set in Git.
	var runner *runs.Runner
	if os.Getenv("AGENT_RUNS") == "on" {
		runner, err = newRunner(gw, kc, notifier)
		if err != nil {
			return err
		}
		cfg.Runs = runner
		slog.Info("agent runs", "hours", runner.Cfg.Hours, "daily_cap", runner.Cfg.DailyCap,
			"deadline", runner.Cfg.Deadline.String(), "model", runner.Cfg.Model, "cluster", kc != nil)
	} else {
		slog.Info("agent runs are off (AGENT_RUNS != on)")
	}
	// Post-deploy smoke: every experiment change is followed until it is live,
	// and taken back when it is not (internal/smoke).
	var watcher *smoke.Watcher
	if os.Getenv("SMOKE") == "on" {
		deadline, err := time.ParseDuration(env("SMOKE_DEADLINE", "20m"))
		if err != nil || deadline < 5*time.Minute {
			return fmt.Errorf("SMOKE_DEADLINE: want a duration of at least 5m")
		}
		watcher = &smoke.Watcher{GW: gw, Repo: ghApp, Cluster: kc, Probe: probe,
			Domain: env("EXPERIMENTS_DOMAIN", "dlddu.dev"), Deadline: deadline, Window: 48 * time.Hour}
		if p, ok := notifier.(notify.Notifier); ok {
			watcher.Push = p.Push
		}
		cfg.Smoke = watcher
		slog.Info("smoke watcher", "deadline", deadline.String(), "cluster", kc != nil)
	}
	// Dev runs: the development agent on venture-loop's own issues (internal/dev).
	var devRunner *dev.Runner
	if os.Getenv("DEV_RUNS") == "on" {
		devRunner, err = newDevRunner(gw, kc, notifier, ghApp)
		if err != nil {
			return err
		}
		cfg.Dev = devRunner
		slog.Info("dev runs", "repo", devRunner.Repo.(*github.DevRepo).App.Repo, "hours", devRunner.Cfg.Hours,
			"daily_cap", devRunner.Cfg.DailyCap, "deadline", devRunner.Cfg.Deadline.String())
	}
	// Questions from agents to the owner: push, answer on the console, default at the deadline.
	desk := &questions.Desk{GW: gw, Loc: settle.KST, ConsoleURL: env("CONSOLE_URL", "https://venture-loop.llkm.nl/")}
	if p, ok := notifier.(notify.Notifier); ok {
		desk.Push = p.Push
	}
	cfg.Questions = desk
	// Instructions from the owner to agents: given on the console, read through history.
	orders := &instructions.Desk{GW: gw}
	cfg.Instructions = orders
	srv := &http.Server{
		Addr:              env("LISTEN_ADDR", "0.0.0.0:8080"),
		Handler:           server.New(gw, cfg),
		ReadHeaderTimeout: 10 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go settleDaily(ctx, gw)
	go pollApprovals(ctx, gw)
	if runner != nil {
		go runner.Loop(ctx, 30*time.Second)
	}
	if watcher != nil {
		go watcher.Loop(ctx, time.Minute)
	}
	if devRunner != nil {
		go devRunner.Loop(ctx, 30*time.Second)
		// The weekly report of the unattended loops, Monday 09:00 KST, as an issue (internal/report).
		if os.Getenv("WEEKLY_REPORT") == "on" {
			rep := &report.Reporter{GW: gw, GH: github.ReportGH{DevRepo: devRunner.Repo.(*github.DevRepo)},
				Loc: settle.KST, Weekday: time.Monday, Hour: 9}
			go rep.Loop(ctx, 10*time.Minute)
		}
	}
	go desk.Loop(ctx.Done(), time.Minute)
	errc := make(chan error, 3)
	go func() { errc <- srv.ListenAndServe() }()
	// The owner's approval page, on its own port: reached only through the
	// IngressRoute behind Authelia (a network policy keeps everything else out).
	var page *http.Server
	if addr := os.Getenv("APPROVALS_LISTEN_ADDR"); addr != "" {
		ap := approvals.New(gw).WithRuns(runner).WithDev(devRunner).WithQuestions(desk).WithInstructions(orders).WithVersion(version).
			WithExperiments(&approvals.ExperimentSource{List: ghApp.Experiments, State: kc.Experiment, Domain: env("EXPERIMENTS_DOMAIN", "dlddu.dev")})
		if devRunner != nil {
			ap = ap.WithReviews(&approvals.ReviewSource{List: devRunner.Repo.(*github.DevRepo).ReviewPRs})
		}
		page = &http.Server{Addr: addr, Handler: ap, ReadHeaderTimeout: 10 * time.Second}
		go func() { errc <- page.ListenAndServe() }()
	}
	// Prometheus metrics, on a port only Alloy may reach (network policy).
	var metricsSrv *http.Server
	if addr := os.Getenv("METRICS_LISTEN_ADDR"); addr != "" {
		metricsSrv = &http.Server{Addr: addr, ReadHeaderTimeout: 10 * time.Second, Handler: metrics.Handler(metrics.Source{
			GW: gw, Runs: runner, Webhooks: server.WebhookCounts, Version: version})}
		go func() { errc <- metricsSrv.ListenAndServe() }()
	}
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if page != nil {
		page.Shutdown(shutdown)
	}
	if metricsSrv != nil {
		metricsSrv.Shutdown(shutdown)
	}
	return srv.Shutdown(shutdown)
}

// settleDaily records yesterday's (KST) settlement once, checking every 15
// minutes, so a restart or a missed tick only delays it.
func settleDaily(ctx context.Context, gw *gateway.Gateway) {
	tick := time.NewTicker(15 * time.Minute)
	defer tick.Stop()
	for {
		if ok, err := gw.RecordDailySettlement(time.Now()); err != nil {
			slog.Error("daily settlement", "error", err)
		} else if ok {
			slog.Info("daily settlement recorded")
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// secretFrom returns a getter for a secret that may change while the process
// runs. <NAME>_FILE (a mounted Secret key, which the kubelet refreshes) wins
// when it is readable and non-empty; otherwise the <NAME> environment variable.
func secretFrom(name string) func() string {
	file, env := os.Getenv(name+"_FILE"), os.Getenv(name)
	return func() string {
		if file != "" {
			if b, err := os.ReadFile(file); err == nil {
				if v := strings.TrimSpace(string(b)); v != "" {
					return v
				}
			}
		}
		return env
	}
}

// pollApprovals asks PocketAide about waiting approvals every 15 seconds.
func pollApprovals(ctx context.Context, gw *gateway.Gateway) {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			pctx, cancel := context.WithTimeout(ctx, 60*time.Second)
			gw.PollApprovals(pctx)
			cancel()
		}
	}
}

// newRunner reads the agent budget from the environment (set in Git).
func newRunner(gw *gateway.Gateway, kc *kube.Client, n gateway.Notifier) (*runs.Runner, error) {
	hours, err := runs.ParseHours(env("AGENT_HOURS", "2,3,4,5"))
	if err != nil {
		return nil, fmt.Errorf("AGENT_HOURS: %w", err)
	}
	daily, err := strconv.Atoi(env("AGENT_DAILY_CAP", "4"))
	if err != nil || daily < 0 {
		return nil, fmt.Errorf("AGENT_DAILY_CAP: want a number >= 0")
	}
	deadline, err := time.ParseDuration(env("AGENT_DEADLINE", "30m"))
	if err != nil || deadline < 5*time.Minute {
		return nil, fmt.Errorf("AGENT_DEADLINE: want a duration of at least 5m")
	}
	r := &runs.Runner{
		GW: gw,
		Launcher: &kube.AgentJobs{
			C: kc, Namespace: env("AGENTS_NAMESPACE", "venture-loop-agents"), Image: os.Getenv("AGENT_IMAGE"),
			GatewayURL:   env("AGENT_GATEWAY_URL", "http://venture-loop.venture-loop.svc.cluster.local"),
			ClaudeSecret: env("AGENT_CLAUDE_SECRET", "venture-loop-claude-code"),
		},
		Cfg: runs.Config{Loc: settle.KST, Hours: hours, DailyCap: daily, Deadline: deadline, Model: env("AGENT_MODEL", "sonnet")},
	}
	if p, ok := n.(notify.Notifier); ok {
		r.Push = p.Push
	}
	return r, nil
}

// probe is the smoke watcher's HTTP check of a public experiment.
func probe(ctx context.Context, url string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "venture-loop-smoke")
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// newDevRunner reads the dev budget a person set (deploy env, changed by PR).
// The same GitHub App as experiment.pr, with its token narrowed to the
// venture-loop repository and to what the dev runner needs.
func newDevRunner(gw *gateway.Gateway, kc *kube.Client, n gateway.Notifier, exp *github.App) (*dev.Runner, error) {
	hours, err := runs.ParseHours(env("DEV_HOURS", "6,7,8"))
	if err != nil {
		return nil, fmt.Errorf("DEV_HOURS: %w", err)
	}
	daily, err := strconv.Atoi(env("DEV_DAILY_CAP", "3"))
	if err != nil || daily < 0 {
		return nil, fmt.Errorf("DEV_DAILY_CAP: want a number >= 0")
	}
	deadline, err := time.ParseDuration(env("DEV_DEADLINE", "30m"))
	if err != nil || deadline < 10*time.Minute {
		return nil, fmt.Errorf("DEV_DEADLINE: want a duration of at least 10m")
	}
	repo := env("DEV_REPO", "dlddu/venture-loop")
	app := &github.App{AppID: exp.AppID, InstallationID: exp.InstallationID, PrivateKey: exp.PrivateKey,
		Repo: repo, HTTP: &http.Client{Timeout: 20 * time.Second}}
	r := &dev.Runner{
		GW:   gw,
		Repo: &github.DevRepo{App: app, Owner: env("DEV_OWNER", "dlddu")},
		Launcher: &kube.DevJobs{
			C: kc, Namespace: env("AGENTS_NAMESPACE", "venture-loop-agents"), Image: os.Getenv("DEV_AGENT_IMAGE"),
			Repo: "https://github.com/" + repo + ".git", ClaudeSecret: env("AGENT_CLAUDE_SECRET", "venture-loop-claude-code"),
		},
		Cfg: dev.Config{Loc: settle.KST, Hours: hours, DailyCap: daily, Deadline: deadline, Model: env("DEV_MODEL", "sonnet")},
	}
	if p, ok := n.(notify.Notifier); ok {
		r.Push = p.Push
	}
	return r, nil
}
