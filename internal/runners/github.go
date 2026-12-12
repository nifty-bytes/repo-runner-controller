package runners

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nifty-bytes/repo-runner-controller/internal/metrics"
)

// Repo is the part of a GitHub repository the reconciler needs.
type Repo struct {
	Name     string `json:"name"`
	FullName string `json:"full_name"`
	Archived bool   `json:"archived"`
	Disabled bool   `json:"disabled"`
	Fork     bool   `json:"fork"`
	PushedAt string `json:"pushed_at"`
	Owner    struct {
		Login string `json:"login"`
	} `json:"owner"`
}

// GitHub lists an account's repositories with the REST API.
type GitHub struct {
	// BaseURL defaults to https://api.github.com.
	BaseURL string
	// Token is optional. Without one only public repositories are listed (and
	// the unauthenticated rate limit of 60 requests an hour applies). With one,
	// /user/repos is used, so private repositories of the token's owner are
	// included. A fine-grained token with "Contents: read" is enough; a classic
	// token with the repo scope (such as ARC's) also works.
	Token string
	// TokenSource, when set, is asked for the token instead (cached for
	// tokenTTL), so a rotated Secret is picked up without a restart.
	TokenSource func(context.Context) (string, error)
	HTTP        *http.Client

	mu       sync.Mutex
	cached   string
	cachedAt time.Time
}

const tokenTTL = time.Minute

func (g *GitHub) token(ctx context.Context) (string, error) {
	if g.TokenSource == nil {
		return g.Token, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cached != "" && time.Since(g.cachedAt) < tokenTTL {
		return g.cached, nil
	}
	t, err := g.TokenSource(ctx)
	if err != nil {
		return "", fmt.Errorf("github: token: %w", err)
	}
	g.cached, g.cachedAt = t, time.Now()
	return t, nil
}

// ListRepos returns every repository owned by owner.
func (g *GitHub) ListRepos(ctx context.Context, owner string) ([]Repo, error) {
	base := g.base()
	tok, err := g.token(ctx)
	if err != nil {
		return nil, err
	}
	var path string
	if tok != "" {
		path = "/user/repos?affiliation=owner"
	} else {
		path = "/users/" + url.PathEscape(owner) + "/repos?type=owner"
	}
	var all []Repo
	for page := 1; page <= 50; page++ {
		var batch []Repo
		if err := g.get(ctx, fmt.Sprintf("%s%s&per_page=100&page=%d", base, path, page), &batch); err != nil {
			return nil, err
		}
		for _, r := range batch {
			if strings.EqualFold(r.Owner.Login, owner) {
				all = append(all, r)
			}
		}
		if len(batch) < 100 {
			return all, nil
		}
	}
	return nil, fmt.Errorf("github: more than 5000 repositories for %s", owner)
}

// HasFile reports whether path exists on the repository's default branch.
func (g *GitHub) HasFile(ctx context.Context, fullName, path string) (bool, error) {
	owner, name, _ := strings.Cut(fullName, "/")
	u := fmt.Sprintf("%s/repos/%s/%s/contents/%s", g.base(), url.PathEscape(owner), url.PathEscape(name), path)
	resp, err := g.do(ctx, u)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound: // no file, or an empty repository
		return false, nil
	}
	return false, fmt.Errorf("github: %s/%s: HTTP %d", fullName, path, resp.StatusCode)
}

// ReadFile returns path's content on the default branch; ok is false when it
// does not exist. At most 64 KiB is read.
func (g *GitHub) ReadFile(ctx context.Context, fullName, path string) (data []byte, ok bool, err error) {
	owner, name, _ := strings.Cut(fullName, "/")
	u := fmt.Sprintf("%s/repos/%s/%s/contents/%s", g.base(), url.PathEscape(owner), url.PathEscape(name), path)
	resp, err := g.doAccept(ctx, u, "application/vnd.github.raw+json")
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		data, err = io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return data, err == nil, err
	case http.StatusNotFound:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil, false, nil
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return nil, false, fmt.Errorf("github: %s/%s: HTTP %d", fullName, path, resp.StatusCode)
}

func (g *GitHub) base() string {
	if b := strings.TrimSuffix(g.BaseURL, "/"); b != "" {
		return b
	}
	return "https://api.github.com"
}

func (g *GitHub) do(ctx context.Context, u string) (*http.Response, error) {
	return g.doAccept(ctx, u, "application/vnd.github+json")
}

func (g *GitHub) doAccept(ctx context.Context, u, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	tok, err := g.token(ctx)
	if err != nil {
		return nil, err
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	c := g.HTTP
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github: %w", err)
	}
	if n, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Remaining"), 10, 64); err == nil {
		metrics.Get().GitHubRateLimit(n)
	}
	return resp, nil
}

func (g *GitHub) get(ctx context.Context, u string, out any) error {
	resp, err := g.do(ctx, u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("github: list repositories: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out); err != nil {
		return fmt.Errorf("github: decode repositories: %w", err)
	}
	return nil
}
