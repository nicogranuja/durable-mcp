package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/worker"

	"github.com/nicogranuja/durable-mcp/internal/github"
	"github.com/nicogranuja/durable-mcp/internal/report"
)

const (
	// maxConcurrentActivities caps how many GitHub requests one worker makes
	// at once. Every report on a worker shares its token, and GitHub counts
	// concurrent requests from one token against its secondary rate limit.
	// A report fetches its pages one at a time; this keeps many reports at
	// once from adding up to a burst.
	maxConcurrentActivities = 4

	// workerStopTimeout is how long a stopping worker lets running
	// activities finish. It matches the activities' start-to-close timeout,
	// so a page being fetched can complete instead of being retried
	// elsewhere.
	workerStopTimeout = time.Minute

	// envActivitiesPerSecond sets -activities-per-second.
	envActivitiesPerSecond = "DURABLE_MCP_ACTIVITIES_PER_SECOND"
)

// workerConfig is the worker's configuration, from flags and the
// environment.
type workerConfig struct {
	temporal     temporalConfig
	metrics      metricsConfig
	githubAPIURL string
	githubToken  string

	// activitiesPerSecond is the task queue's activity rate limit, or 0
	// for none.
	activitiesPerSecond float64
}

// parseWorkerFlags reads the worker's configuration. Each flag defaults to
// an environment variable, and then to a value that works with a local
// Temporal development server. The GitHub token is read only from the
// environment, so it does not show up in process listings or shell history.
func parseWorkerFlags(args []string, getenv func(string) string, stderr io.Writer) (workerConfig, error) {
	cfg := workerConfig{githubToken: getenv("GITHUB_TOKEN")}
	fs := flag.NewFlagSet("durable-mcp worker", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg.temporal.register(fs, getenv, "poll")
	cfg.metrics.register(fs, getenv)
	fs.StringVar(&cfg.githubAPIURL, "github-api-url", envOr(getenv, "GITHUB_API_URL", github.DefaultBaseURL),
		"GitHub REST API `URL`, for GitHub Enterprise Server (env GITHUB_API_URL)")
	activitiesPerSecond, envErr := envRate(getenv, envActivitiesPerSecond)
	fs.Float64Var(&cfg.activitiesPerSecond, "activities-per-second", activitiesPerSecond,
		"`rate` of activity starts the Temporal server allows on the task queue, across all workers; 0 means no limit (env "+
			envActivitiesPerSecond+")")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), `durable-mcp worker runs the Temporal worker for repository reports. It
polls a task queue for the RepositoryReport workflow and its activities,
and stops on SIGINT or SIGTERM.

Usage:
  durable-mcp worker [flags]

Environment:
  GITHUB_TOKEN  GitHub token for API requests. Without one, GitHub allows
                60 requests per hour and only public repositories.

Flags:
`)
		fs.PrintDefaults()
	}

	// Parse reports its own errors, followed by the usage message; report
	// the checks below the same way.
	if err := fs.Parse(args); err != nil {
		return workerConfig{}, err
	}
	if flagSet(fs, "activities-per-second") {
		envErr = nil
	}
	err := errors.Join(cfg.temporal.check(), cfg.metrics.check(), envErr, checkRate(cfg.activitiesPerSecond))
	if fs.NArg() > 0 {
		err = fmt.Errorf("unexpected arguments: %q", fs.Args())
	}
	if err != nil {
		fmt.Fprintln(fs.Output(), err)
		fs.Usage()
		return workerConfig{}, err
	}
	return cfg, nil
}

// envRate returns the rate in the environment variable key, or 0 if it is
// unset or empty. On a parse error it returns 0 and the error, for the
// caller to report unless a flag overrides it.
func envRate(getenv func(string) string, key string) (float64, error) {
	v := getenv(key)
	if v == "" {
		return 0, nil
	}
	r, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a number such as 2.5", key, v)
	}
	return r, nil
}

// checkRate checks an -activities-per-second value.
func checkRate(r float64) error {
	if math.IsNaN(r) || math.IsInf(r, 0) || r < 0 {
		return fmt.Errorf("-activities-per-second must be a number of 0 or more, got %v", r)
	}
	return nil
}

// runWorker runs the worker subcommand until ctx is canceled and returns
// the process exit code.
func runWorker(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) int {
	cfg, err := parseWorkerFlags(args, getenv, stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		return 2 // already reported
	}

	logger := slog.New(slog.NewTextHandler(stderr, nil))
	if err := serveWorker(ctx, cfg, logger); err != nil {
		logger.Error("Worker failed", "Error", err)
		return 1
	}
	return 0
}

// serveWorker connects to Temporal and runs a worker for the report
// workflow and activities until ctx is canceled.
func serveWorker(ctx context.Context, cfg workerConfig, logger *slog.Logger) error {
	tel, stopTelemetry, err := startTelemetry(ctx, "worker", cfg.metrics, logger)
	if err != nil {
		return err
	}
	// Deferred before the client closes, so it runs after: the worker's
	// last metrics and spans are exported once it has stopped.
	defer stopTelemetry()

	gh, err := github.New(cfg.githubToken, github.WithBaseURL(cfg.githubAPIURL),
		github.WithHTTPClient(&http.Client{Transport: tel.HTTPTransport(nil)}))
	if err != nil {
		return err
	}
	if cfg.githubToken == "" {
		logger.Warn("GITHUB_TOKEN is not set: GitHub allows 60 unauthenticated requests per hour, for public repositories only")
	}

	// With traces on, the tracing interceptor, set on the client, applies to
	// the worker too: workflow and activity spans continue the trace of the
	// tool call that started the job.
	interceptors, err := tel.TemporalInterceptors()
	if err != nil {
		return fmt.Errorf("configure Temporal tracing: %w", err)
	}
	c, err := client.DialContext(ctx, client.Options{
		HostPort:       cfg.temporal.address,
		Namespace:      cfg.temporal.namespace,
		Logger:         log.NewStructuredLogger(logger),
		MetricsHandler: tel.TemporalMetricsHandler(),
		Interceptors:   interceptors,
	})
	if err != nil {
		return fmt.Errorf("connect to Temporal at %s: %w", cfg.temporal.address, err)
	}
	defer c.Close()

	w := worker.New(c, cfg.temporal.taskQueue, worker.Options{
		MaxConcurrentActivityExecutionSize: maxConcurrentActivities,
		WorkerStopTimeout:                  workerStopTimeout,
		// Zero leaves the SDK's default, which is no limit.
		TaskQueueActivitiesPerSecond: cfg.activitiesPerSecond,
		// The workflow schedules activities by name; see report.Register.
		DisableRegistrationAliasing: true,
		// Counts every activity attempt, retries included.
		Interceptors: []interceptor.WorkerInterceptor{report.NewMetricsInterceptor()},
	})
	report.Register(w, report.NewActivities(gh))

	// Run stops the worker when interrupt is closed, which happens when ctx
	// is canceled by SIGINT or SIGTERM.
	interrupt := make(chan any)
	stop := context.AfterFunc(ctx, func() { close(interrupt) })
	defer stop()
	return w.Run(interrupt)
}
