// Package runners keeps one self-hosted GitHub Actions runner per opted-in
// repository. nifty-bytes is a personal account, where runners can only be
// registered per repository, so every app repository needs its own
// RunnerDeployment (actions-runner-controller, summerwind API).
//
// A repository opts in by having a blueprint.yaml at its root (on the default
// branch). The reconciler lists the owner's repositories, checks for the file,
// applies a RunnerDeployment for each repository that has it, and deletes the
// RunnerDeployments it created for repositories that no longer do. The check is
// cached per repository until its pushed_at changes, so a pass costs one listing
// call plus one call per repository pushed since the last pass. It only touches
// objects carrying its managed-by label, and deletes nothing in a pass where any
// check failed.
package runners

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nifty-bytes/repo-runner-controller/internal/metrics"
	"github.com/nifty-bytes/repo-runner-controller/internal/tracer"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const (
	apiVersion = "actions.summerwind.dev/v1alpha1"
	resource   = "runnerdeployments"

	managedByLabel = "app.kubernetes.io/managed-by"
	managedBy      = "repo-runner-controller"
	componentLabel = "app.kubernetes.io/component"
	component      = "repo-runner"
	repoAnnotation = "repo-runner-controller/repository"
)

// Lister lists an owner's repositories and checks for a file in one.
type Lister interface {
	ListRepos(ctx context.Context, owner string) ([]Repo, error)
	HasFile(ctx context.Context, fullName, path string) (bool, error)
}

// Kube is the part of the Kubernetes client the reconciler uses.
type Kube interface {
	Apply(ctx context.Context, path string, obj map[string]any) error
	ListNames(ctx context.Context, path, labelSelector string) ([]string, error)
	Delete(ctx context.Context, path string) error
}

// Reconciler creates and deletes per-repository RunnerDeployments.
type Reconciler struct {
	GitHub Lister
	Kube   Kube
	Owner  string
	// File is the opt-in file at the repository root, e.g. blueprint.yaml.
	// Several comma-separated paths opt in when any one exists, e.g.
	// "blueprint.yaml,.github/runner.yaml" for repositories that only build
	// images (an engine like bifrost) and have no blueprint of their own.
	File      string
	Namespace string
	// Template is the RunnerDeployment's spec.template.spec; repository is set
	// per repository and overrides any value here.
	Template map[string]any
	// Replicas per repository; 0 means 1.
	Replicas int
	Log      *slog.Logger

	checked map[string]check // full name -> last file check
}

type check struct {
	pushedAt string
	has      bool
}

// Result says what one reconcile did.
type Result struct {
	Repositories []string // repositories with a runner, owner/name
	Deleted      []string // RunnerDeployments removed
}

// Reconcile runs one pass. A failure to list repositories changes nothing.
func (r *Reconciler) Reconcile(ctx context.Context) (res Result, err error) {
	ctx, span := otel.Tracer(tracer.Name).Start(ctx, "runners.reconcile")
	start := time.Now()
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.SetAttributes(attribute.Int("runners.count", len(res.Repositories)),
			attribute.Int("runners.deleted", len(res.Deleted)))
		span.End()
		metrics.Get().RunnerReconcile(ctx, time.Since(start).Seconds(), res.Repositories, len(res.Deleted), err)
	}()

	repos, err := r.GitHub.ListRepos(ctx, r.Owner)
	if err != nil {
		return res, err
	}
	if r.checked == nil {
		r.checked = map[string]check{}
	}
	var errs []error
	checkFailed := false
	want := map[string]Repo{} // RunnerDeployment name -> repo
	seen := map[string]bool{}
	for _, repo := range repos {
		if repo.Archived || repo.Disabled || repo.Fork {
			continue
		}
		seen[repo.FullName] = true
		c, ok := r.checked[repo.FullName]
		if !ok || c.pushedAt != repo.PushedAt || repo.PushedAt == "" {
			has, err := r.hasAnyFile(ctx, repo.FullName)
			if err != nil {
				errs = append(errs, err)
				checkFailed = true
				if !ok {
					continue
				}
				has = c.has // keep the last answer
			} else {
				c = check{pushedAt: repo.PushedAt, has: has}
				r.checked[repo.FullName] = c
			}
			c.has = has
		}
		if c.has {
			want[Name(repo.Name)] = repo
		}
	}
	for name := range r.checked {
		if !seen[name] {
			delete(r.checked, name)
		}
	}

	collection := fmt.Sprintf("/apis/%s/namespaces/%s/%s", apiVersion, r.Namespace, resource)
	for _, name := range slices.Sorted(maps.Keys(want)) {
		repo := want[name]
		if err := r.Kube.Apply(ctx, collection+"/"+name, r.object(name, repo.FullName)); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", repo.FullName, err))
			continue
		}
		res.Repositories = append(res.Repositories, repo.FullName)
	}

	if checkFailed {
		// A repository we could not check may still need its runner.
		return res, errors.Join(errs...)
	}
	have, err := r.Kube.ListNames(ctx, collection, managedByLabel+"="+managedBy+","+componentLabel+"="+component)
	if err != nil {
		return res, errors.Join(append(errs, err)...)
	}
	for _, name := range have {
		if _, ok := want[name]; ok {
			continue
		}
		if err := r.Kube.Delete(ctx, collection+"/"+name); err != nil {
			errs = append(errs, fmt.Errorf("delete %s: %w", name, err))
			continue
		}
		res.Deleted = append(res.Deleted, name)
		r.Log.InfoContext(ctx, "runner removed", "runnerdeployment", name)
	}
	return res, errors.Join(errs...)
}

func (r *Reconciler) object(name, fullName string) map[string]any {
	spec := maps.Clone(r.Template)
	if spec == nil {
		spec = map[string]any{}
	}
	spec["repository"] = fullName
	replicas := r.Replicas
	if replicas <= 0 {
		replicas = 1
	}
	return map[string]any{
		"apiVersion": apiVersion,
		"kind":       "RunnerDeployment",
		"metadata": map[string]any{
			"name":        name,
			"namespace":   r.Namespace,
			"labels":      map[string]string{managedByLabel: managedBy, componentLabel: component},
			"annotations": map[string]string{repoAnnotation: fullName},
		},
		"spec": map[string]any{
			"replicas": replicas,
			"template": map[string]any{"spec": spec},
		},
	}
}

var invalid = regexp.MustCompile(`[^a-z0-9-]+`)

// Name is the RunnerDeployment name for a repository: <repo>-runner, made a
// valid DNS label. Long names are shortened with a hash so runner pod names,
// which add suffixes, stay under 63 characters.
func Name(repo string) string {
	n := strings.Trim(invalid.ReplaceAllString(strings.ToLower(repo), "-"), "-")
	if n == "" {
		n = "repo"
	}
	const maxLen = 40 // leaves room for "-runner" and ARC's pod suffixes
	if len(n) > maxLen-len("-runner") {
		sum := sha256.Sum256([]byte(repo))
		n = strings.TrimRight(n[:maxLen-len("-runner")-9], "-") + "-" + hex.EncodeToString(sum[:])[:8]
	}
	return n + "-runner"
}

// Loop reconciles at startup and then every interval until ctx ends. ok, when
// not nil, is called after each successful pass.
func (r *Reconciler) Loop(ctx context.Context, interval time.Duration, ok func()) {
	t := time.NewTicker(interval)
	defer t.Stop()
	var last string
	for {
		res, err := r.Reconcile(ctx)
		if err != nil {
			r.Log.ErrorContext(ctx, "runner reconcile failed", "err", err)
		} else if ok != nil {
			ok()
		}
		if s := strings.Join(res.Repositories, ","); s != last && err == nil {
			r.Log.InfoContext(ctx, "runners reconciled", "repositories", res.Repositories, "file", r.File)
			last = s
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// optInFiles lists the comma-separated paths in File.
func (r *Reconciler) optInFiles() []string {
	var files []string
	for _, f := range strings.Split(r.File, ",") {
		if f = strings.Trim(strings.TrimSpace(f), "/"); f != "" {
			files = append(files, f)
		}
	}
	return files
}

// hasAnyFile reports whether the repository has one of the opt-in files.
// It stops at the first hit; an error on any path fails the check.
func (r *Reconciler) hasAnyFile(ctx context.Context, fullName string) (bool, error) {
	for _, f := range r.optInFiles() {
		has, err := r.GitHub.HasFile(ctx, fullName, f)
		if err != nil || has {
			return has, err
		}
	}
	return false, nil
}
