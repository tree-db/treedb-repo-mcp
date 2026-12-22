package daemon

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLoopbackPprofHandlers(t *testing.T) {
	mux := http.NewServeMux()
	registerLoopbackPprofHandlers(mux)

	t.Run("allows_direct_loopback", func(t *testing.T) {
		for _, remote := range []string{"127.0.0.1:41234", "[::1]:41234", "[::ffff:127.0.0.1]:41234"} {
			for _, path := range []string{"/debug/pprof/", "/debug/pprof/cmdline"} {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.RemoteAddr = remote
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("remote=%s path=%s status=%d, want 200 (body=%q)", remote, path, rec.Code, rec.Body.String())
				}
			}
		}
	})

	t.Run("rejects_non_loopback", func(t *testing.T) {
		for _, remote := range []string{"192.168.0.5:41234", "10.0.0.1:8080", "[2001:db8::1]:443", "", "@", "not-an-addr"} {
			req := httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil)
			req.RemoteAddr = remote
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("remote=%q status=%d, want 403", remote, rec.Code)
			}
		}
	})

	t.Run("rejects_proxied_loopback", func(t *testing.T) {
		for _, hdr := range proxyForwardingHeaders {
			req := httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil)
			req.RemoteAddr = "127.0.0.1:41234"
			req.Header.Set(hdr, "203.0.113.10")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("header=%s status=%d, want 403", hdr, rec.Code)
			}
		}
	})
}

func TestLoopbackPprofDisabledByDefault(t *testing.T) {
	mux := http.NewServeMux()
	req := httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil)
	req.RemoteAddr = "127.0.0.1:41234"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status=%d, want 404 when pprof is not registered", rec.Code)
	}
}
