// Command service runs repo-runner-controller: it gives every repository of a
// GitHub account that has a blueprint.yaml at its root its own self-hosted
// runner (an actions-runner-controller RunnerDeployment).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nifty-bytes/repo-runner-controller/internal/config"
	apihttp "github.com/nifty-bytes/repo-runner-controller/internal/http"
	"github.com/nifty-bytes/repo-runner-controller/internal/kube"
	"github.com/nifty-bytes/repo-runner-controller/internal/logger"
	"github.com/nifty-bytes/repo-runner-controller/internal/runners"
	"github.com/nifty-bytes/repo-runner-controller/internal/tracer"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := logger.New(cfg.LogLevel)
	slog.SetDefault(log)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	shutdownTelemetry, err := tracer.Setup(ctx, cfg.OtelEnabled, cfg.OtelServiceName, version)
	if err != nil {
		return err
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTelemetry(c); err != nil {
			log.Error("telemetry shutdown", "err", err)
		}
	}()

	kc, err := kube.NewInCluster(func(rt http.RoundTripper) http.RoundTripper { return tracer.NewTransport(rt, "kubernetes") })
	if err != nil {
		return err
	}

	gh := &runners.GitHub{
		BaseURL: cfg.GitHubAPIURL,
		Token:   cfg.GitHubToken,
		HTTP:    &http.Client{Transport: tracer.NewTransport(nil, "github"), Timeout: 30 * time.Second},
	}
	if s := cfg.GitHubTokenSecret; s != "" {
		p := strings.Split(s, "/")
		gh.TokenSource = func(ctx context.Context) (string, error) {
			return kc.SecretValue(ctx, p[0], p[1], p[2])
		}
	} else if cfg.GitHubToken == "" {
		log.Warn("no GitHub token: only public repositories get runners")
	}
	rec := &runners.Reconciler{
		GitHub:    gh,
		Kube:      kc,
		Owner:     cfg.Owner,
		File:      cfg.File,
		Namespace: cfg.Namespace,
		Template:  cfg.Template,
		Profiles:  cfg.Profiles,
		Replicas:  cfg.Replicas,
		Log:       log,
	}

	var ready atomic.Bool
	go rec.Loop(ctx, cfg.Interval, func() { ready.Store(true) })

	srv := apihttp.NewServer(cfg.ListenAddr, apihttp.Routes(version, &ready))
	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.ListenAddr, "version", version, "owner", cfg.Owner,
			"file", cfg.File, "namespace", cfg.Namespace)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
		close(errc)
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(c)
}
