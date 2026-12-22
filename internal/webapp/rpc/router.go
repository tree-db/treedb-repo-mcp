package rpc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultMaxBodyBytes is the default maximum allowed JSON request body size (1 MiB).
	DefaultMaxBodyBytes int64 = 1 << 20
	// DefaultRequestIDHeader is the default HTTP header used for request IDs.
	DefaultRequestIDHeader = "X-Request-Id"
)

// Empty represents an empty RPC request or response payload.
type Empty struct{}

type requestIDContextKey struct{}

// WithRequestID returns a copy of ctx carrying the given request ID.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDContextKey{}, id)
}

// RequestIDFromContext returns the request ID stored in ctx, or "".
func RequestIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(requestIDContextKey{}).(string)
	return id
}

// RouteMeta describes a registered typed RPC route.
type RouteMeta struct {
	Method     string
	Path       string
	Name       string
	Public     bool
	Scope      string
	ReqType    reflect.Type
	RespType   reflect.Type
	HasReqBody bool
}

// RouteOption configures a registered route.
type RouteOption func(*RouteMeta)

// WithName overrides the generated client method name for a route.
func WithName(name string) RouteOption {
	return func(m *RouteMeta) {
		m.Name = strings.TrimSpace(name)
	}
}

// WithPublic marks a route as bypassing AuthFunc.
func WithPublic() RouteOption {
	return func(m *RouteMeta) {
		m.Public = true
	}
}

// WithScope attaches an authorization scope string to the route metadata.
func WithScope(scope string) RouteOption {
	return func(m *RouteMeta) {
		m.Scope = strings.TrimSpace(scope)
	}
}

// RequestIDFunc extracts or generates a request ID for an incoming HTTP request.
type RequestIDFunc func(r *http.Request) string

// AuthFunc authenticates and authorizes an incoming HTTP request against route metadata.
// Returning a non-nil error aborts handling with the uniform JSON error envelope.
type AuthFunc func(r *http.Request, meta RouteMeta) (context.Context, error)

// TelemetryEvent describes the outcome of a single RPC invocation.
type TelemetryEvent struct {
	RequestID string
	Method    string
	Path      string
	RouteName string
	Status    int
	Duration  time.Duration
	Err       error
}

// TelemetryFunc observes RPC execution after the handler finishes.
type TelemetryFunc func(ev TelemetryEvent)

// RouterOptions configures a Router.
type RouterOptions struct {
	MaxBodyBytes    int64
	RequestIDHeader string
	RequestIDFunc   RequestIDFunc
	AuthFunc        AuthFunc
	TelemetryFunc   TelemetryFunc
}

// Router is a typed RPC/HTTP router with uniform middleware and JSON error envelopes.
type Router struct {
	mu              sync.RWMutex
	mux             *http.ServeMux
	routes          []RouteMeta
	maxBodyBytes    int64
	requestIDHeader string
	requestIDFunc   RequestIDFunc
	authFunc        AuthFunc
	telemetryFunc   TelemetryFunc
}

// NewRouter constructs a Router with sensible defaults.
func NewRouter(opts RouterOptions) *Router {
	maxBody := opts.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = DefaultMaxBodyBytes
	}
	reqIDHeader := strings.TrimSpace(opts.RequestIDHeader)
	if reqIDHeader == "" {
		reqIDHeader = DefaultRequestIDHeader
	}
	reqIDFunc := opts.RequestIDFunc
	if reqIDFunc == nil {
		header := reqIDHeader
		reqIDFunc = func(r *http.Request) string {
			if existing := strings.TrimSpace(r.Header.Get(header)); existing != "" {
				return existing
			}
			return generateRequestID()
		}
	}
	return &Router{
		mux:             http.NewServeMux(),
		maxBodyBytes:    maxBody,
		requestIDHeader: reqIDHeader,
		requestIDFunc:   reqIDFunc,
		authFunc:        opts.AuthFunc,
		telemetryFunc:   opts.TelemetryFunc,
	}
}

// Routes returns a copy of all registered route metadata in registration order.
func (r *Router) Routes() []RouteMeta {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]RouteMeta, len(r.routes))
	copy(out, r.routes)
	return out
}

// ServeHTTP dispatches incoming requests through the uniform request-ID and error envelope layer.
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	handler, pattern := r.mux.Handler(req)
	if pattern == "" {
		reqID := r.assignRequestID(w, req)
		writeError(w, reqID, ErrNotFound("route not found"))
		return
	}
	handler.ServeHTTP(w, req)
}

func (r *Router) assignRequestID(w http.ResponseWriter, req *http.Request) string {
	reqID := strings.TrimSpace(r.requestIDFunc(req))
	if reqID == "" {
		reqID = generateRequestID()
	}
	w.Header().Set(r.requestIDHeader, reqID)
	return reqID
}

// Handle registers a typed RPC handler on r for the given HTTP method and path.
// Middleware executes in order: request-ID -> auth/ACL hook -> telemetry hook -> strict JSON decode -> handler.
func Handle[Req, Resp any](
	r *Router,
	method string,
	path string,
	fn func(ctx context.Context, req Req) (Resp, error),
	opts ...RouteOption,
) {
	if r == nil {
		panic("rpc.Handle: nil router")
	}
	if fn == nil {
		panic("rpc.Handle: nil handler")
	}
	method = strings.ToUpper(strings.TrimSpace(method))
	path = strings.TrimSpace(path)
	if method == "" {
		panic("rpc.Handle: empty HTTP method")
	}
	if path == "" || !strings.HasPrefix(path, "/") {
		panic("rpc.Handle: path must start with '/'")
	}

	reqType := reflect.TypeFor[Req]()
	respType := reflect.TypeFor[Resp]()

	meta := RouteMeta{
		Method:     method,
		Path:       path,
		ReqType:    reqType,
		RespType:   respType,
		HasReqBody: methodAllowsBody(method) && !isEmptyType(reqType),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&meta)
		}
	}
	if meta.Name == "" {
		meta.Name = deriveMethodName(meta.Method, meta.Path)
	}

	r.mu.Lock()
	r.routes = append(r.routes, meta)
	r.mu.Unlock()

	pattern := meta.Method + " " + meta.Path
	r.mux.HandleFunc(pattern, func(w http.ResponseWriter, req *http.Request) {
		// 1. Request-ID middleware
		reqID := r.assignRequestID(w, req)
		ctx := WithRequestID(req.Context(), reqID)
		req = req.WithContext(ctx)

		// 2. Auth/ACL hook (skipped for public routes)
		if r.authFunc != nil && !meta.Public {
			nextCtx, err := r.authFunc(req, meta)
			if err != nil {
				writeError(w, reqID, err)
				return
			}
			if nextCtx != nil {
				ctx = nextCtx
				if RequestIDFromContext(ctx) == "" {
					ctx = WithRequestID(ctx, reqID)
				}
				req = req.WithContext(ctx)
			}
		}

		// 3. Telemetry hook wraps decode + handler execution
		start := time.Now()
		var handlerErr error
		status := http.StatusOK
		defer func() {
			if r.telemetryFunc != nil {
				r.telemetryFunc(TelemetryEvent{
					RequestID: reqID,
					Method:    meta.Method,
					Path:      meta.Path,
					RouteName: meta.Name,
					Status:    status,
					Duration:  time.Since(start),
					Err:       handlerErr,
				})
			}
		}()

		// 4. Strict JSON decode with DisallowUnknownFields and body size limit
		var reqVal Req
		if meta.HasReqBody {
			if err := decodeStrictJSON(w, req, r.maxBodyBytes, &reqVal); err != nil {
				handlerErr = err
				status = writeError(w, reqID, err)
				return
			}
		}

		// 5. Invoke typed handler
		respVal, err := fn(ctx, reqVal)
		if err != nil {
			handlerErr = err
			status = writeError(w, reqID, err)
			return
		}

		// 6. Encode typed JSON response
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if isEmptyType(respType) {
			_, _ = w.Write([]byte("{}\n"))
			return
		}
		if err := json.NewEncoder(w).Encode(respVal); err != nil {
			handlerErr = err
		}
	})
}

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	if r.Body == nil {
		return ErrBadRequest("request body is required")
	}
	defer r.Body.Close()

	limited := http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(limited)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return errPayloadTooLarge("request body exceeds maximum allowed size")
		}
		if errors.Is(err, io.EOF) {
			return ErrBadRequest("request body is required")
		}
		return ErrBadRequest(fmt.Sprintf("invalid JSON body: %v", err))
	}

	// Reject trailing garbage after the first JSON value.
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return errPayloadTooLarge("request body exceeds maximum allowed size")
		}
		return ErrBadRequest("request body must contain a single JSON object")
	}

	return nil
}

func methodAllowsBody(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodDelete, http.MethodOptions:
		return false
	default:
		return true
	}
}

func isEmptyType(t reflect.Type) bool {
	if t == nil {
		return true
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.Kind() == reflect.Struct && t.NumField() == 0
}

func generateRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("req-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
