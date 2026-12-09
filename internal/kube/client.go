// Package kube is a tiny Kubernetes API client using the pod's service account:
// it applies objects with server-side apply, lists and deletes them, and reads
// Secret values.
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	saDir        = "/var/run/secrets/kubernetes.io/serviceaccount"
	fieldManager = "repo-runner-controller"
)

// Client calls the API server.
type Client struct {
	base      string
	tokenFile string
	http      *http.Client
}

// NewInCluster builds a client from the pod environment. wrap may add
// instrumentation around the TLS transport.
func NewInCluster(wrap func(http.RoundTripper) http.RoundTripper) (*Client, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, fmt.Errorf("kube: not running in a cluster (KUBERNETES_SERVICE_HOST unset)")
	}
	ca, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("kube: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("kube: no certificates in ca.crt")
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	var rt http.RoundTripper = t
	if wrap != nil {
		rt = wrap(rt)
	}
	return &Client{
		base:      "https://" + net.JoinHostPort(host, port),
		tokenFile: saDir + "/token",
		http:      &http.Client{Transport: rt, Timeout: 30 * time.Second},
	}, nil
}

// Apply creates or updates any object with server-side apply. path is the
// object's API path, e.g. /apis/<group>/<version>/namespaces/<ns>/<resource>/<name>.
func (c *Client) Apply(ctx context.Context, path string, obj map[string]any) error {
	body, err := json.Marshal(obj)
	if err != nil {
		return fmt.Errorf("kube: encode: %w", err)
	}
	resp, err := c.do(ctx, http.MethodPatch, path+"?fieldManager="+fieldManager+"&force=true", "application/apply-patch+yaml", body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return apiError("apply "+path, resp)
	}
	return nil
}

// ListNames returns the names of the objects in a collection path that match
// the label selector.
func (c *Client) ListNames(ctx context.Context, path, labelSelector string) ([]string, error) {
	resp, err := c.do(ctx, http.MethodGet, path+"?labelSelector="+url.QueryEscape(labelSelector), "application/json", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, apiError("list "+path, resp)
	}
	var out struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("kube: decode list: %w", err)
	}
	names := make([]string, 0, len(out.Items))
	for _, it := range out.Items {
		names = append(names, it.Metadata.Name)
	}
	return names, nil
}

// Delete removes an object; a missing object is not an error.
func (c *Client) Delete(ctx context.Context, path string) error {
	resp, err := c.do(ctx, http.MethodDelete, path, "application/json", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusAccepted, http.StatusNotFound:
		return nil
	}
	return apiError("delete "+path, resp)
}

func (c *Client) do(ctx context.Context, method, path, contentType string, body []byte) (*http.Response, error) {
	token, err := os.ReadFile(c.tokenFile) // re-read: projected tokens rotate
	if err != nil {
		return nil, fmt.Errorf("kube: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	return c.http.Do(req)
}

func apiError(op string, resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var st struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &st) == nil && st.Message != "" {
		return fmt.Errorf("kube: %s: %s (HTTP %d)", op, st.Message, resp.StatusCode)
	}
	return fmt.Errorf("kube: %s: HTTP %d", op, resp.StatusCode)
}

// SecretValue reads one key of a Secret.
func (c *Client) SecretValue(ctx context.Context, namespace, name, key string) (string, error) {
	resp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/namespaces/%s/secrets/%s", url.PathEscape(namespace), url.PathEscape(name)), "application/json", nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", apiError("get secret "+namespace+"/"+name, resp)
	}
	var out struct {
		Data map[string][]byte `json:"data"` // base64 in JSON, decoded by encoding/json
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", fmt.Errorf("kube: decode secret: %w", err)
	}
	v, ok := out.Data[key]
	if !ok {
		return "", fmt.Errorf("kube: secret %s/%s has no key %q", namespace, name, key)
	}
	return strings.TrimSpace(string(v)), nil
}
