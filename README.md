# repo-runner-controller

Gives every repository of a GitHub account that has a `blueprint.yaml` at its
root its own self-hosted GitHub Actions runner, and removes the runner when the
file goes away. Repositories that only build images and are not apps (an engine
such as bifrost, pushed to Zot and used by other apps) opt in with
`.github/runner.yaml` instead.

Why: on a personal GitHub account, self-hosted runners can only be registered
per repository. Each app repository needs an in-cluster runner for its deploy
job (it calls in-cluster services such as app-versions-controller), so without
this every new repository needs a hand-written `RunnerDeployment`.

## How it works

Every `interval` (5m) the controller:

1. Lists the owner's repositories (one paginated call).
2. Skips archived repositories and forks, and checks the rest for one of the
   comma-separated paths in `file` (`blueprint.yaml,.github/runner.yaml`) on the
   default branch. A check is cached until the
   repository's `pushed_at` changes, so a pass costs one listing call plus one
   call per repository pushed since the last pass.
3. Applies a `RunnerDeployment` (actions-runner-controller, summerwind API) named
   `<repo>-runner` in `runners.namespace`, from `runners.template`, with
   `repository: <owner>/<repo>`.
4. Deletes the `RunnerDeployment`s it created (labels
   `app.kubernetes.io/managed-by=repo-runner-controller`,
   `app.kubernetes.io/component=repo-runner`) whose repository no longer
   qualifies. A pass where listing or any check failed deletes nothing.

Workflows select the runners with `runs-on: [self-hosted, github-runner]`.

### Runner profiles

The default runner is small and has no Docker. A repository that builds and
tests in the cluster can ask for a bigger one the admin offers in
`runners.profiles`, by naming it in `.github/runner.yaml`:

```yaml
# .github/runner.yaml
profile: build
```

The profile's keys replace the template's (`dockerEnabled`, `resources`, ...),
its labels are added, and so is the profile name, so a workflow can also ask for
`runs-on: [self-hosted, github-runner, build]`. An unknown name logs a warning
and uses the default template.

The controller never registers runners: actions-runner-controller (ARC) does,
with its own token.

## Permissions

- Kubernetes: a Role in `runners.namespace` for `runnerdeployments` only. With
  `githubToken.fromSecret`, a second Role grants `get` on that one Secret.
- GitHub: GET requests only. Without a token only public repositories are seen,
  within the 60 requests/hour unauthenticated limit. Use a classic token with
  the `repo` scope (for example ARC's, through `githubToken.fromSecret`) or a
  fine-grained token with "All repositories" and "Contents: read". With
  `fromSecret` the token is re-read every minute, so rotation needs no restart.

## Configuration

All settings are environment variables; the chart's `values.yaml` maps to them.

| Variable | Default | |
| --- | --- | --- |
| `OWNER` | – (required) | GitHub account to scan |
| `FILE` | `blueprint.yaml,.github/runner.yaml` | Opt-in files (comma-separated); any one gives a runner |
| `INTERVAL` | `5m` | Time between passes (at least `1m`) |
| `RUNNER_NAMESPACE` | `actions-runner` | Where RunnerDeployments are created |
| `REPLICAS`, `RUNNER_TEMPLATE` | `1`, – | Runners per repository and `spec.template.spec` (JSON) |
| `RUNNER_PROFILES` | – | Named overrides of the template (JSON, chart `runners.profiles`), picked with `profile: <name>` in `.github/runner.yaml` |
| `GITHUB_TOKEN`, `GITHUB_TOKEN_SECRET` | – | Token, or `namespace/name/key` of a Secret holding it |
| `GITHUB_API_URL` | `https://api.github.com` | GitHub API |
| `OTEL_ENABLED`, `OTEL_EXPORTER_OTLP_ENDPOINT` | `false`, – | Telemetry |
| `LISTEN_ADDR`, `LOG_LEVEL` | `:8080`, `info` | Probes and logging |

## Telemetry

With `OTEL_ENABLED=true`, traces and metrics go over OTLP/HTTP (for SigNoz: the
collector on port 4318). Logs are JSON on stdout with `trace_id` and `span_id`. Counters
and histograms are sent as deltas (SigNoz otherwise drops the first increment of
each new series); `OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE` overrides it.

- Spans: `runners.reconcile` per pass, with client spans for GitHub and Kubernetes.
- Metrics: `rrc.reconciles` (counter, result), `rrc.reconcile.duration`
  (histogram, s), `rrc.runners` (gauge), `rrc.runner` (gauge, 1 per repository,
  attribute repository), `rrc.runners.removed` (counter),
  `rrc.reconcile.last_success` (gauge), `rrc.github.rate_limit.remaining`
  (gauge), `http.client.request.duration` (histogram, peer.service).
- The SigNoz dashboard "Platform controllers" in main-cluster
  (`infrastructure/observability/signoz/dashboards`) charts these.

Probes: `/healthz`, `/readyz` (ok after the first successful pass), `/version`.

## Develop

```sh
make test   # go test -race ./...
make lint   # gofmt, go vet, helm lint
```

Needs a cluster to run (it uses the pod's service account).

## Release

release-please on merge to `master`: it opens a release PR, and merging that tags
`vX.Y.Z` and publishes `ghcr.io/nifty-bytes/repo-runner-controller:X.Y.Z` and the
chart `oci://ghcr.io/nifty-bytes/charts/repo-runner-controller`. PR titles must
be conventional commits (squash merges).

Repository setting needed once: Settings → Actions → General → "Allow GitHub
Actions to create and approve pull requests". After the first release, set both
ghcr packages to **public**.

## License

GPL-3.0; see [LICENSE](LICENSE).
