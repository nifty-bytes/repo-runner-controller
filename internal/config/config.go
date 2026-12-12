// Package config loads the controller configuration from environment variables.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds all runtime settings.
type Config struct {
	ListenAddr string
	LogLevel   string

	// Owner is the GitHub account whose repositories are scanned.
	Owner string
	// File is the opt-in file at a repository's root.
	File string
	// Namespace is where RunnerDeployments are created (ARC's watch namespace).
	Namespace string
	Interval  time.Duration
	Replicas  int
	// Template is the RunnerDeployment spec.template.spec.
	Template map[string]any
	// Profiles are named overrides of Template (RUNNER_PROFILES, JSON).
	Profiles map[string]map[string]any

	GitHubAPIURL string
	// GitHubToken is optional; without it only public repositories are seen.
	GitHubToken string
	// GitHubTokenSecret, "namespace/name/key", reads the token from a Secret
	// through the API instead (e.g. ARC's token), overriding GitHubToken.
	GitHubTokenSecret string

	OtelEnabled     bool
	OtelServiceName string
}

// Load reads the configuration from the environment.
func Load() (*Config, error) {
	c := &Config{
		ListenAddr:        env("LISTEN_ADDR", ":8080"),
		LogLevel:          env("LOG_LEVEL", "info"),
		Owner:             env("OWNER", ""),
		File:              env("FILE", "blueprint.yaml,.github/runner.yaml"),
		Namespace:         env("RUNNER_NAMESPACE", "actions-runner"),
		GitHubAPIURL:      env("GITHUB_API_URL", "https://api.github.com"),
		GitHubToken:       strings.TrimSpace(os.Getenv("GITHUB_TOKEN")),
		GitHubTokenSecret: env("GITHUB_TOKEN_SECRET", ""),
		OtelServiceName:   env("OTEL_SERVICE_NAME", "repo-runner-controller"),
	}
	var err error
	if c.Interval, err = durationEnv("INTERVAL", 5*time.Minute); err != nil {
		return nil, err
	}
	if c.Replicas, err = intEnv("REPLICAS", 1); err != nil {
		return nil, err
	}
	if c.OtelEnabled, err = boolEnv("OTEL_ENABLED", false); err != nil {
		return nil, err
	}
	if raw := os.Getenv("RUNNER_TEMPLATE"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &c.Template); err != nil {
			return nil, fmt.Errorf("RUNNER_TEMPLATE: %w", err)
		}
	}
	if raw := os.Getenv("RUNNER_PROFILES"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &c.Profiles); err != nil {
			return nil, fmt.Errorf("RUNNER_PROFILES: %w", err)
		}
	}
	if c.Owner == "" {
		return nil, fmt.Errorf("OWNER is required")
	}
	if c.GitHubTokenSecret != "" && len(strings.Split(c.GitHubTokenSecret, "/")) != 3 {
		return nil, fmt.Errorf("GITHUB_TOKEN_SECRET must be namespace/name/key")
	}
	if c.Interval < time.Minute {
		return nil, fmt.Errorf("INTERVAL must be at least 1m")
	}
	return c, nil
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func intEnv(key string, def int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return n, nil
}

func boolEnv(key string, def bool) (bool, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s: %w", key, err)
	}
	return b, nil
}

func durationEnv(key string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return d, nil
}
