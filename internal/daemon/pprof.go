package daemon

import (
	"net"
	"net/http"
	"net/http/pprof"
	"net/netip"
	"strings"
)

var proxyForwardingHeaders = []string{
	"Forwarded",
	"X-Forwarded-For",
	"X-Real-IP",
	"CF-Connecting-IP",
	"True-Client-IP",
	"X-Client-IP",
}

// isLoopbackDirectRequest reports whether r originated directly from a loopback
// peer (127.0.0.0/8 or ::1) with no reverse-proxy forwarding headers.
func isLoopbackDirectRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	for _, hdr := range proxyForwardingHeaders {
		if strings.TrimSpace(r.Header.Get(hdr)) != "" {
			return false
		}
	}
	raw := strings.TrimSpace(r.RemoteAddr)
	if raw == "" {
		return false
	}
	if ap, err := netip.ParseAddrPort(raw); err == nil {
		return ap.Addr().Unmap().IsLoopback()
	}
	host, _, err := net.SplitHostPort(raw)
	if err != nil {
		host = raw
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(host))
	if err != nil {
		return false
	}
	return addr.Unmap().IsLoopback()
}

func requireLoopbackDirect(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackDirectRequest(r) {
			http.Error(w, "pprof endpoint is restricted to direct loopback requests", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// registerLoopbackPprofHandlers explicitly registers net/http/pprof handlers on
// mux without importing net/http/pprof for its DefaultServeMux side effect.
// Every handler rejects non-loopback and proxied requests with 403 Forbidden.
func registerLoopbackPprofHandlers(mux *http.ServeMux) {
	mux.HandleFunc("/debug/pprof/", requireLoopbackDirect(pprof.Index))
	mux.HandleFunc("/debug/pprof/cmdline", requireLoopbackDirect(pprof.Cmdline))
	mux.HandleFunc("/debug/pprof/profile", requireLoopbackDirect(pprof.Profile))
	mux.HandleFunc("/debug/pprof/symbol", requireLoopbackDirect(pprof.Symbol))
	mux.HandleFunc("/debug/pprof/trace", requireLoopbackDirect(pprof.Trace))
}
