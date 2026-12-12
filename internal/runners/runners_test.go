package runners

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

type fakeLister struct {
	repos   []Repo
	err     error
	files   map[string]bool // full name -> has blueprint.yaml, or "full name/path" -> has path
	failing map[string]bool // full name -> HasFile errors
	content map[string]string // "full name/path" -> content for ReadFile
	calls   []string
}

func (f *fakeLister) ReadFile(_ context.Context, fullName, path string) ([]byte, bool, error) {
	f.calls = append(f.calls, "read:"+fullName+"/"+path)
	c, ok := f.content[fullName+"/"+path]
	return []byte(c), ok, nil
}

func (f *fakeLister) ListRepos(context.Context, string) ([]Repo, error) { return f.repos, f.err }

func (f *fakeLister) HasFile(_ context.Context, fullName, path string) (bool, error) {
	f.calls = append(f.calls, fullName+"/"+path)
	if f.failing[fullName] {
		return false, errors.New("rate limited")
	}
	if has, ok := f.files[fullName+"/"+path]; ok {
		return has, nil
	}
	return f.files[fullName] && path == "blueprint.yaml", nil
}

type fakeKube struct {
	objects map[string]map[string]any // path -> object
	deleted []string
}

func (k *fakeKube) Apply(_ context.Context, path string, obj map[string]any) error {
	k.objects[path] = obj
	return nil
}

func (k *fakeKube) ListNames(_ context.Context, collection, selector string) ([]string, error) {
	var out []string
	for p, o := range k.objects {
		labels, _ := o["metadata"].(map[string]any)["labels"].(map[string]string)
		if strings.HasPrefix(p, collection+"/") && labels[managedByLabel] == managedBy && labels[componentLabel] == component {
			out = append(out, strings.TrimPrefix(p, collection+"/"))
		}
	}
	return out, nil
}

func (k *fakeKube) Delete(_ context.Context, path string) error {
	delete(k.objects, path)
	k.deleted = append(k.deleted, path)
	return nil
}

func repo(name string) Repo {
	r := Repo{Name: name, FullName: "nifty-bytes/" + name, PushedAt: "2026-12-01T00:00:00Z"}
	r.Owner.Login = "nifty-bytes"
	return r
}

const col = "/apis/actions.summerwind.dev/v1alpha1/namespaces/actions-runner/runnerdeployments"

func newReconciler(l Lister, k Kube) *Reconciler {
	return &Reconciler{
		GitHub: l, Kube: k, Owner: "nifty-bytes", File: "blueprint.yaml", Namespace: "actions-runner",
		Template: map[string]any{"labels": []any{"github-runner"}, "dockerEnabled": false, "repository": "ignored"},
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestReconcileCreatesAndDeletes(t *testing.T) {
	archived := repo("old")
	archived.Archived = true
	fork := repo("forked")
	fork.Fork = true
	k := &fakeKube{objects: map[string]map[string]any{
		// Created earlier for a repository that dropped its blueprint.yaml.
		col + "/gone-runner": {"metadata": map[string]any{"labels": map[string]string{managedByLabel: managedBy, componentLabel: component}}},
		// Not ours: must survive.
		col + "/manual-runner": {"metadata": map[string]any{"labels": map[string]string{}}},
	}}
	gh := &fakeLister{
		repos: []Repo{repo("authy"), repo("Demo.Go_WebApp"), repo("notes"), archived, fork},
		files: map[string]bool{
			"nifty-bytes/authy": true, "nifty-bytes/Demo.Go_WebApp": true,
			"nifty-bytes/old": true, "nifty-bytes/forked": true,
		},
	}
	r := newReconciler(gh, k)

	res, err := r.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"nifty-bytes/authy", "nifty-bytes/Demo.Go_WebApp"}; !slices.Equal(res.Repositories, want) {
		t.Fatalf("repositories = %v, want %v", res.Repositories, want)
	}
	if !slices.Equal(k.deleted, []string{col + "/gone-runner"}) {
		t.Fatalf("deleted = %v", k.deleted)
	}
	if _, ok := k.objects[col+"/manual-runner"]; !ok {
		t.Fatal("unmanaged RunnerDeployment was deleted")
	}
	obj, ok := k.objects[col+"/authy-runner"]
	if !ok {
		t.Fatalf("authy-runner not applied: %v", k.objects)
	}
	b, _ := json.Marshal(obj)
	for _, s := range []string{`"repository":"nifty-bytes/authy"`, `"kind":"RunnerDeployment"`, `"replicas":1`, `"labels":["github-runner"]`} {
		if !strings.Contains(string(b), s) {
			t.Errorf("object misses %s: %s", s, b)
		}
	}
	if _, ok := k.objects[col+"/demo-go-webapp-runner"]; !ok {
		t.Errorf("demo-go-webapp-runner not applied")
	}
	if r.Template["repository"] != "ignored" {
		t.Error("template was mutated")
	}
	if want := []string{"nifty-bytes/authy/blueprint.yaml", "nifty-bytes/Demo.Go_WebApp/blueprint.yaml", "nifty-bytes/notes/blueprint.yaml"}; !slices.Equal(gh.calls, want) {
		t.Fatalf("checks = %v", gh.calls)
	}

	// Unchanged pushed_at: no new checks. A push to notes that adds the file: one check.
	gh.calls = nil
	gh.repos[2].PushedAt = "2026-12-09T00:00:00Z"
	gh.files["nifty-bytes/notes"] = true
	res, err = r.Reconcile(context.Background())
	if err != nil || len(res.Repositories) != 3 || !slices.Equal(gh.calls, []string{"nifty-bytes/notes/blueprint.yaml"}) {
		t.Fatalf("second pass: res = %v, err = %v, checks = %v", res, err, gh.calls)
	}
}

func TestReconcileFailedCheckDeletesNothing(t *testing.T) {
	k := &fakeKube{objects: map[string]map[string]any{
		col + "/authy-runner": {"metadata": map[string]any{"labels": map[string]string{managedByLabel: managedBy, componentLabel: component}}},
	}}
	gh := &fakeLister{repos: []Repo{repo("authy")}, failing: map[string]bool{"nifty-bytes/authy": true}}
	_, err := newReconciler(gh, k).Reconcile(context.Background())
	if err == nil || len(k.deleted) != 0 {
		t.Fatalf("err = %v, deleted = %v", err, k.deleted)
	}
}

func TestReconcileListFailureChangesNothing(t *testing.T) {
	k := &fakeKube{objects: map[string]map[string]any{
		col + "/authy-runner": {"metadata": map[string]any{"labels": map[string]string{managedByLabel: managedBy, componentLabel: component}}},
	}}
	_, err := newReconciler(&fakeLister{err: errors.New("boom")}, k).Reconcile(context.Background())
	if err == nil || len(k.deleted) != 0 {
		t.Fatalf("err = %v, deleted = %v", err, k.deleted)
	}
}

func TestName(t *testing.T) {
	for in, want := range map[string]string{
		"authy":          "authy-runner",
		"Demo.Go_WebApp": "demo-go-webapp-runner",
		"--x--":          "x-runner",
	} {
		if got := Name(in); got != want {
			t.Errorf("Name(%q) = %q, want %q", in, got, want)
		}
	}
	long := Name(strings.Repeat("a", 80))
	if len(long) > 40 || !strings.HasSuffix(long, "-runner") || long == Name(strings.Repeat("a", 81)) {
		t.Errorf("long name %q", long)
	}
}

func TestGitHubListRepos(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.String())
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "no auth", http.StatusUnauthorized)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/repos/") {
			http.NotFound(w, r)
			return
		}
		page := r.URL.Query().Get("page")
		var out []Repo
		if page == "1" {
			for range 100 {
				out = append(out, repo("a"))
			}
			other := repo("b")
			other.Owner.Login = "someone-else"
			out[0] = other
		} else {
			out = []Repo{repo("c")}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	calls := 0
	g := &GitHub{BaseURL: srv.URL, HTTP: srv.Client(), TokenSource: func(context.Context) (string, error) {
		calls++
		return "tok", nil
	}}
	repos, err := g.ListRepos(context.Background(), "nifty-bytes")
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 100 || repos[99].Name != "c" || len(paths) != 2 || !strings.HasPrefix(paths[0], "/user/repos?affiliation=owner") {
		t.Fatalf("got %d repos, paths %v", len(repos), paths)
	}

	paths = nil
	if ok, err := g.HasFile(context.Background(), "nifty-bytes/authy", "blueprint.yaml"); err != nil || ok || paths[0] != "/repos/nifty-bytes/authy/contents/blueprint.yaml" {
		t.Fatalf("HasFile = %v, %v, paths %v", ok, err, paths)
	}

	if calls != 1 {
		t.Fatalf("token source called %d times, want 1 (cached)", calls)
	}

	g.TokenSource = nil
	paths = nil
	if _, err := g.ListRepos(context.Background(), "nifty-bytes"); err == nil || !strings.HasPrefix(paths[0], "/users/nifty-bytes/repos?type=owner") {
		t.Fatalf("err = %v, paths %v", err, paths)
	}
}

func TestReconcileOptInFiles(t *testing.T) {
	k := &fakeKube{objects: map[string]map[string]any{}}
	gh := &fakeLister{
		repos: []Repo{repo("authy"), repo("bifrost"), repo("notes")},
		files: map[string]bool{
			"nifty-bytes/authy":                       true,
			"nifty-bytes/bifrost/.github/runner.yaml": true,
		},
	}
	r := newReconciler(gh, k)
	r.File = " blueprint.yaml , /.github/runner.yaml/,"

	res, err := r.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"nifty-bytes/authy", "nifty-bytes/bifrost"}; !slices.Equal(res.Repositories, want) {
		t.Fatalf("repositories = %v, want %v", res.Repositories, want)
	}
	// authy stops at blueprint.yaml; the others check both files.
	want := []string{
		"nifty-bytes/authy/blueprint.yaml",
		"nifty-bytes/bifrost/blueprint.yaml", "nifty-bytes/bifrost/.github/runner.yaml",
		"nifty-bytes/notes/blueprint.yaml", "nifty-bytes/notes/.github/runner.yaml",
	}
	if !slices.Equal(gh.calls, want) {
		t.Fatalf("calls = %v, want %v", gh.calls, want)
	}
}

func TestParseProfile(t *testing.T) {
	for in, want := range map[string]string{
		"# comment only\n":                      "",
		"# opt in\nprofile: build\n":            "build",
		"profile: \"build\"  # big runner\r\n": "build",
		"  profile: indented\n":                  "",
		"profiles: x\n":                          "",
	} {
		if got := ParseProfile([]byte(in)); got != want {
			t.Errorf("ParseProfile(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProfiles(t *testing.T) {
	k := &fakeKube{objects: map[string]map[string]any{}}
	gh := &fakeLister{
		repos: []Repo{repo("bifrost"), repo("authy"), repo("odd")},
		files: map[string]bool{
			"nifty-bytes/bifrost/.github/runner.yaml": true, "nifty-bytes/authy": true,
			"nifty-bytes/odd/.github/runner.yaml": true,
		},
		content: map[string]string{
			"nifty-bytes/bifrost/.github/runner.yaml": "# build Rust here\nprofile: build\n",
			"nifty-bytes/odd/.github/runner.yaml":     "profile: huge\n",
		},
	}
	r := newReconciler(gh, k)
	r.File = "blueprint.yaml,.github/runner.yaml"
	r.Profiles = map[string]map[string]any{
		"build": {"dockerEnabled": true, "labels": []any{"large"}, "resources": map[string]any{"limits": map[string]any{"memory": "8Gi"}}},
	}
	if _, err := r.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	spec := func(name string) string {
		obj := k.objects["/apis/"+apiVersion+"/namespaces/actions-runner/"+resource+"/"+name]
		b, _ := json.Marshal(obj["spec"].(map[string]any)["template"])
		return string(b)
	}
	b := spec("bifrost-runner")
	for _, s := range []string{`"dockerEnabled":true`, `"labels":["github-runner","large","build"]`, `"memory":"8Gi"`} {
		if !strings.Contains(b, s) {
			t.Errorf("bifrost runner misses %s: %s", s, b)
		}
	}
	for _, name := range []string{"authy-runner", "odd-runner"} {
		if s := spec(name); !strings.Contains(s, `"labels":["github-runner"]`) || strings.Contains(s, "dockerEnabled\":true") {
			t.Errorf("%s should use the default template: %s", name, s)
		}
	}
	if r.Template["labels"].([]any)[0] != "github-runner" || len(r.Template["labels"].([]any)) != 1 {
		t.Errorf("template labels were mutated: %v", r.Template["labels"])
	}
}

func TestGitHubReadFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Accept") != "application/vnd.github.raw+json":
			http.Error(w, "want raw", http.StatusBadRequest)
		case r.URL.Path == "/repos/nifty-bytes/bifrost/contents/.github/runner.yaml":
			_, _ = io.WriteString(w, "profile: build\n")
		case r.URL.Path == "/repos/nifty-bytes/boom/contents/.github/runner.yaml":
			http.Error(w, "nope", http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	g := &GitHub{BaseURL: srv.URL, HTTP: srv.Client(), TokenSource: func(context.Context) (string, error) { return "", nil }}
	data, ok, err := g.ReadFile(context.Background(), "nifty-bytes/bifrost", RunnerFile)
	if err != nil || !ok || string(data) != "profile: build\n" {
		t.Fatalf("ReadFile = %q, %v, %v", data, ok, err)
	}
	if _, ok, err := g.ReadFile(context.Background(), "nifty-bytes/none", RunnerFile); ok || err != nil {
		t.Fatalf("missing file: ok=%v err=%v", ok, err)
	}
	if _, _, err := g.ReadFile(context.Background(), "nifty-bytes/boom", RunnerFile); err == nil {
		t.Fatal("want an error on HTTP 403")
	}
}
