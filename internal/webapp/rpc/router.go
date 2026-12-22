package rpc

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/buger/jsonparser"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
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
type requestContextKey struct{}

// WithRequestID returns a copy of ctx carrying the given request ID.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDContextKey{}, id)
}

// RequestIDFromContext returns the request ID stored in ctx, or "".
func RequestIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(requestIDContextKey{}).(string)
	return id
}

func withRequest(ctx context.Context, req *http.Request) context.Context {
	return context.WithValue(ctx, requestContextKey{}, req)
}

// PathValue returns the named ServeMux wildcard path value stored in ctx, or "".
func PathValue(ctx context.Context, name string) string {
	if ctx == nil {
		return ""
	}
	req, _ := ctx.Value(requestContextKey{}).(*http.Request)
	if req == nil {
		return ""
	}
	return req.PathValue(name)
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
	routeByPattern  map[string]RouteMeta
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
		routeByPattern:  make(map[string]RouteMeta),
		maxBodyBytes:    maxBody,
		requestIDHeader: reqIDHeader,
		requestIDFunc:   reqIDFunc,
		authFunc:        opts.AuthFunc,
		telemetryFunc:   opts.TelemetryFunc,
	}
}

// HasAuthFunc reports whether the router has an AuthFunc configured.
func (r *Router) HasAuthFunc() bool {
	return r != nil && r.authFunc != nil
}

// MatchRoute returns the RouteMeta for the route selected by r for req.
func (r *Router) MatchRoute(req *http.Request) (RouteMeta, bool) {
	if r == nil || req == nil {
		return RouteMeta{}, false
	}
	_, pattern := r.mux.Handler(req)
	if pattern == "" {
		return RouteMeta{}, false
	}
	r.mu.RLock()
	meta, ok := r.routeByPattern[pattern]
	r.mu.RUnlock()
	return meta, ok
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
	_, pattern := r.mux.Handler(req)
	if pattern == "" {
		reqID := r.assignRequestID(w, req)
		writeError(w, reqID, ErrNotFound("route not found"))
		return
	}
	r.mux.ServeHTTP(w, req)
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

	pattern := meta.Method + " " + meta.Path

	r.mu.Lock()
	r.routes = append(r.routes, meta)
	if r.routeByPattern == nil {
		r.routeByPattern = make(map[string]RouteMeta)
	}
	r.routeByPattern[pattern] = meta
	r.mu.Unlock()

	r.mux.HandleFunc(pattern, func(w http.ResponseWriter, req *http.Request) {
		// 1. Request-ID middleware
		reqID := r.assignRequestID(w, req)
		ctx := WithRequestID(req.Context(), reqID)
		ctx = withRequest(ctx, req)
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
				if _, ok := ctx.Value(requestContextKey{}).(*http.Request); !ok {
					ctx = withRequest(ctx, req)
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
		if err := jsoncodec.NewEncoder(w).Encode(respVal); err != nil {
			handlerErr = err
		}
	})
}

var (
	timeType       = reflect.TypeFor[time.Time]()
	rawMessageType = reflect.TypeFor[jsoncodec.RawMessage]()
)

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	if r.Body == nil {
		return ErrBadRequest("request body is required")
	}
	defer r.Body.Close()

	limited := http.MaxBytesReader(w, r.Body, maxBytes)
	raw, err := jsoncodec.ReadAllAndTrim(limited, 0)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return errPayloadTooLarge("request body exceeds maximum allowed size")
		}
		return ErrBadRequest(fmt.Sprintf("invalid JSON body: %v", err))
	}
	if len(raw) == 0 {
		return ErrBadRequest("request body is required")
	}
	if !jsoncodec.Valid(raw) {
		return ErrBadRequest("invalid JSON body: malformed JSON or trailing data")
	}

	rv := reflect.ValueOf(dst)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return ErrBadRequest("invalid decode target")
	}

	dt := jsonValueType(raw)
	if dt == jsonparser.Unknown {
		return ErrBadRequest("invalid JSON body: unknown value type")
	}
	if err := decodeStrictValue(raw, dt, rv.Elem()); err != nil {
		return ErrBadRequest(fmt.Sprintf("invalid JSON body: %v", err))
	}
	return nil
}

func jsonValueType(raw []byte) jsonparser.ValueType {
	if len(raw) == 0 {
		return jsonparser.NotExist
	}
	switch raw[0] {
	case '{':
		return jsonparser.Object
	case '[':
		return jsonparser.Array
	case '"':
		return jsonparser.String
	case 't', 'f':
		return jsonparser.Boolean
	case 'n':
		return jsonparser.Null
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return jsonparser.Number
	default:
		return jsonparser.Unknown
	}
}

func decodeStrictValue(raw []byte, dt jsonparser.ValueType, rv reflect.Value) error {
	if dt == jsonparser.Null {
		rv.Set(reflect.Zero(rv.Type()))
		return nil
	}

	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			rv.Set(reflect.New(rv.Type().Elem()))
		}
		return decodeStrictValue(raw, dt, rv.Elem())
	}

	if rv.Type() == timeType {
		t, err := jsoncodec.DecodeTime(raw, dt)
		if err != nil {
			return err
		}
		rv.Set(reflect.ValueOf(t))
		return nil
	}

	if rv.Type() == rawMessageType {
		rv.SetBytes(jsoncodec.RawValue(raw, dt))
		return nil
	}

	switch rv.Kind() {
	case reflect.Struct:
		return decodeStrictStruct(raw, dt, rv)
	case reflect.String:
		var scratch []byte
		s, err := jsoncodec.String(raw, dt, &scratch)
		if err != nil {
			return err
		}
		rv.SetString(s)
		return nil
	case reflect.Bool:
		b, err := jsoncodec.Bool(raw, dt)
		if err != nil {
			return err
		}
		rv.SetBool(b)
		return nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := jsoncodec.Int64(raw, dt)
		if err != nil {
			return err
		}
		if rv.OverflowInt(n) {
			return fmt.Errorf("integer overflow for type %s", rv.Type())
		}
		rv.SetInt(n)
		return nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		n, err := jsoncodec.Uint64(raw, dt)
		if err != nil {
			return err
		}
		if rv.OverflowUint(n) {
			return fmt.Errorf("unsigned integer overflow for type %s", rv.Type())
		}
		rv.SetUint(n)
		return nil
	case reflect.Float32, reflect.Float64:
		f, err := jsoncodec.Float64(raw, dt)
		if err != nil {
			return err
		}
		if rv.OverflowFloat(f) {
			return fmt.Errorf("float overflow for type %s", rv.Type())
		}
		rv.SetFloat(f)
		return nil
	case reflect.Slice:
		if rv.Type().Elem().Kind() == reflect.Uint8 && dt == jsonparser.String {
			var scratch []byte
			s, err := jsoncodec.String(raw, dt, &scratch)
			if err != nil {
				return err
			}
			b, err := base64.StdEncoding.DecodeString(s)
			if err != nil {
				return err
			}
			rv.SetBytes(b)
			return nil
		}
		if dt != jsonparser.Array {
			return fmt.Errorf("expected JSON array for %s", rv.Type())
		}
		slice := reflect.MakeSlice(rv.Type(), 0, 0)
		if err := jsoncodec.DecodeArray(raw, func(val []byte, elemDT jsonparser.ValueType) error {
			elem := reflect.New(rv.Type().Elem()).Elem()
			if err := decodeStrictValue(val, elemDT, elem); err != nil {
				return err
			}
			slice = reflect.Append(slice, elem)
			return nil
		}); err != nil {
			return err
		}
		rv.Set(slice)
		return nil
	case reflect.Map:
		if rv.Type().Key().Kind() != reflect.String {
			return fmt.Errorf("unsupported map key type %s", rv.Type().Key())
		}
		if dt != jsonparser.Object {
			return fmt.Errorf("expected JSON object for %s", rv.Type())
		}
		m := reflect.MakeMap(rv.Type())
		if err := jsoncodec.DecodeObject(raw, func(key, val []byte, valDT jsonparser.ValueType) error {
			elem := reflect.New(rv.Type().Elem()).Elem()
			if err := decodeStrictValue(val, valDT, elem); err != nil {
				return err
			}
			m.SetMapIndex(reflect.ValueOf(string(key)).Convert(rv.Type().Key()), elem)
			return nil
		}); err != nil {
			return err
		}
		rv.Set(m)
		return nil
	case reflect.Interface:
		v, err := jsoncodec.DecodeAnyValue(raw, dt)
		if err != nil {
			return err
		}
		if v == nil {
			rv.Set(reflect.Zero(rv.Type()))
			return nil
		}
		rv.Set(reflect.ValueOf(v))
		return nil
	default:
		return fmt.Errorf("unsupported type %s", rv.Type())
	}
}

type structFieldIndex struct {
	index []int
}

func collectStructFields(t reflect.Type, prefix []int, out map[string]structFieldIndex) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		idx := append(append([]int(nil), prefix...), i)
		if f.Anonymous && name == "" && f.Type.Kind() == reflect.Struct && f.Type != timeType {
			collectStructFields(f.Type, idx, out)
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[name] = structFieldIndex{index: idx}
	}
}

func decodeStrictStruct(raw []byte, dt jsonparser.ValueType, rv reflect.Value) error {
	if dt != jsonparser.Object {
		return fmt.Errorf("expected JSON object for %s", rv.Type())
	}
	fields := make(map[string]structFieldIndex, rv.NumField())
	collectStructFields(rv.Type(), nil, fields)
	return jsoncodec.DecodeObject(raw, func(key, val []byte, valDT jsonparser.ValueType) error {
		k := string(key)
		fi, ok := fields[k]
		if !ok {
			return fmt.Errorf("unknown field %q", k)
		}
		fv := rv.FieldByIndex(fi.index)
		return decodeStrictValue(val, valDT, fv)
	})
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
