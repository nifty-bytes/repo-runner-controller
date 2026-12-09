package kube

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestApplyListDelete(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.String())
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case http.MethodPatch:
			if r.Header.Get("Content-Type") != "application/apply-patch+yaml" || len(b) == 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			_, _ = io.WriteString(w, `{"items":[{"metadata":{"name":"a"}},{"metadata":{"name":"b"}}]}`)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Client{base: srv.URL, tokenFile: tok, http: srv.Client()}
	ctx := context.Background()
	const col = "/apis/x/v1/namespaces/ns/things"

	if err := c.Apply(ctx, col+"/a", map[string]any{"kind": "Thing"}); err != nil {
		t.Fatal(err)
	}
	names, err := c.ListNames(ctx, col, "a=b,c=d")
	if err != nil || !slices.Equal(names, []string{"a", "b"}) {
		t.Fatalf("names = %v, err = %v", names, err)
	}
	if err := c.Delete(ctx, col+"/a"); err != nil {
		t.Fatalf("delete of a missing object: %v", err)
	}
	want := []string{
		"PATCH " + col + "/a?fieldManager=repo-runner-controller&force=true",
		"GET " + col + "?labelSelector=a%3Db%2Cc%3Dd",
		"DELETE " + col + "/a",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("requests = %q", got)
	}
}

func TestSecretValue(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces/actions-runner/secrets/tok" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, `{"data":{"github_token":"Z2hwX2FiYwo="}}`) // "ghp_abc\n"
	}))
	defer srv.Close()
	tok := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(tok, []byte("x"), 0o600)
	c := &Client{base: srv.URL, tokenFile: tok, http: srv.Client()}
	v, err := c.SecretValue(context.Background(), "actions-runner", "tok", "github_token")
	if err != nil || v != "ghp_abc" {
		t.Fatalf("v = %q, err = %v", v, err)
	}
	if _, err := c.SecretValue(context.Background(), "actions-runner", "tok", "nope"); err == nil {
		t.Fatal("missing key accepted")
	}
}
