package http

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestProbes(t *testing.T) {
	var ready atomic.Bool
	h := Routes("1.2.3", &ready)
	get := func(p string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		return rec.Code
	}
	if get("/healthz") != 200 || get("/readyz") != 503 || get("/version") != 200 {
		t.Fatal("unexpected probe status before ready")
	}
	ready.Store(true)
	if get("/readyz") != 200 {
		t.Fatal("not ready after Store(true)")
	}
}
