package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type echoReq struct {
	Message string `json:"message"`
	Count   int    `json:"count,omitempty"`
}

type echoResp struct {
	Echoed    string    `json:"echoed"`
	Count     int       `json:"count"`
	RequestID string    `json:"request_id"`
	At        time.Time `json:"at"`
}

type healthResp struct {
	OK bool `json:"ok"`
}

type nestedNode struct {
	ID       string            `json:"id"`
	Tags     []string          `json:"tags,omitempty"`
	Meta     map[string]string `json:"meta,omitempty"`
	Next     *nestedNode       `json:"next,omitempty"`
	Internal string            `json:"-"`
}

func TestTypedRoundTrip(t *testing.T) {
	r := NewRouter(RouterOptions{})
	Handle(r, http.MethodPost, "/api/echo", func(ctx context.Context, req echoReq) (echoResp, error) {
		return echoResp{
			Echoed:    req.Message,
			Count:     req.Count * 2,
			RequestID: RequestIDFromContext(ctx),
			At:        time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		}, nil
	}, WithName("echo"))

	Handle(r, http.MethodGet, "/api/health", func(ctx context.Context, _ Empty) (healthResp, error) {
		return healthResp{OK: true}, nil
	}, WithPublic())

	// POST round-trip
	body := `{"message":"hello","count":3}`
	req := httptest.NewRequest(http.MethodPost, "/api/echo", strings.NewReader(body))
	req.Header.Set("X-Request-Id", "req-abc-123")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Request-Id"); got != "req-abc-123" {
		t.Fatalf("expected X-Request-Id req-abc-123, got %q", got)
	}
	var resp echoResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Echoed != "hello" || resp.Count != 6 || resp.RequestID != "req-abc-123" {
		t.Fatalf("unexpected response: %+v", resp)
	}

	// GET with Empty request
	getReq := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	getRec := httptest.NewRecorder()
	r.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for health, got %d: %s", getRec.Code, getRec.Body.String())
	}
	if getRec.Header().Get("X-Request-Id") == "" {
		t.Fatalf("expected generated X-Request-Id header")
	}
	var h healthResp
	if err := json.Unmarshal(getRec.Body.Bytes(), &h); err != nil {
		t.Fatalf("decode health response: %v", err)
	}
	if !h.OK {
		t.Fatalf("expected ok=true")
	}
}

func TestMiddlewareOrder(t *testing.T) {
	var mu sync.Mutex
	var order []string
	record := func(step string) {
		mu.Lock()
		order = append(order, step)
		mu.Unlock()
	}

	type principalKey struct{}

	r := NewRouter(RouterOptions{
		RequestIDFunc: func(r *http.Request) string {
			record("request-id")
			return "ordered-req-1"
		},
		AuthFunc: func(r *http.Request, meta RouteMeta) (context.Context, error) {
			record("auth")
			if RequestIDFromContext(r.Context()) != "ordered-req-1" {
				t.Errorf("auth did not receive request ID in context")
			}
			return context.WithValue(r.Context(), principalKey{}, "alice"), nil
		},
		TelemetryFunc: func(ev TelemetryEvent) {
			record("telemetry")
			if ev.RequestID != "ordered-req-1" {
				t.Errorf("telemetry request ID = %q, want ordered-req-1", ev.RequestID)
			}
			if ev.Status != http.StatusOK {
				t.Errorf("telemetry status = %d, want 200", ev.Status)
			}
			if ev.RouteName != "orderedOp" {
				t.Errorf("telemetry route name = %q, want orderedOp", ev.RouteName)
			}
		},
	})

	Handle(r, http.MethodPost, "/api/ordered", func(ctx context.Context, req echoReq) (echoResp, error) {
		record("handler")
		user, _ := ctx.Value(principalKey{}).(string)
		return echoResp{Echoed: user + ":" + req.Message, RequestID: RequestIDFromContext(ctx)}, nil
	}, WithName("orderedOp"))

	req := httptest.NewRequest(http.MethodPost, "/api/ordered", strings.NewReader(`{"message":"ping"}`))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	want := []string{"request-id", "auth", "handler", "telemetry"}
	if !slices.Equal(order, want) {
		t.Fatalf("middleware order = %v, want %v", order, want)
	}
}

func TestAuthDenialAndPublicBypass(t *testing.T) {
	r := NewRouter(RouterOptions{
		AuthFunc: func(r *http.Request, meta RouteMeta) (context.Context, error) {
			tok := r.Header.Get("Authorization")
			if tok == "" {
				return nil, ErrUnauthorized("missing token")
			}
			if meta.Scope == "admin" && tok != "Bearer admin" {
				return nil, ErrForbidden("admin scope required")
			}
			return r.Context(), nil
		},
	})

	Handle(r, http.MethodGet, "/api/public", func(ctx context.Context, _ Empty) (healthResp, error) {
		return healthResp{OK: true}, nil
	}, WithPublic())

	Handle(r, http.MethodGet, "/api/admin", func(ctx context.Context, _ Empty) (healthResp, error) {
		return healthResp{OK: true}, nil
	}, WithScope("admin"))

	// Public bypasses auth
	pubRec := httptest.NewRecorder()
	r.ServeHTTP(pubRec, httptest.NewRequest(http.MethodGet, "/api/public", nil))
	if pubRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for public route, got %d", pubRec.Code)
	}

	// Missing token -> 401 envelope
	unauthReq := httptest.NewRequest(http.MethodGet, "/api/admin", nil)
	unauthReq.Header.Set("X-Request-Id", "req-unauth")
	unauthRec := httptest.NewRecorder()
	r.ServeHTTP(unauthRec, unauthReq)
	assertErrorEnvelope(t, unauthRec, http.StatusUnauthorized, "unauthorized", "missing token", "req-unauth")

	// Wrong scope -> 403 envelope
	forbReq := httptest.NewRequest(http.MethodGet, "/api/admin", nil)
	forbReq.Header.Set("Authorization", "Bearer user")
	forbReq.Header.Set("X-Request-Id", "req-forb")
	forbRec := httptest.NewRecorder()
	r.ServeHTTP(forbRec, forbReq)
	assertErrorEnvelope(t, forbRec, http.StatusForbidden, "forbidden", "admin scope required", "req-forb")

	// Authorized admin -> 200
	okReq := httptest.NewRequest(http.MethodGet, "/api/admin", nil)
	okReq.Header.Set("Authorization", "Bearer admin")
	okRec := httptest.NewRecorder()
	r.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for authorized admin, got %d", okRec.Code)
	}
}

func TestStrictDecodingAndBodyLimit(t *testing.T) {
	r := NewRouter(RouterOptions{MaxBodyBytes: 64})
	Handle(r, http.MethodPost, "/api/echo", func(ctx context.Context, req echoReq) (echoResp, error) {
		return echoResp{Echoed: req.Message}, nil
	})

	// Unknown field rejected
	req := httptest.NewRequest(http.MethodPost, "/api/echo", strings.NewReader(`{"message":"ok","extra":true}`))
	req.Header.Set("X-Request-Id", "req-unknown")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	assertErrorEnvelope(t, rec, http.StatusBadRequest, "bad_request", "", "req-unknown")

	// Trailing garbage rejected
	req2 := httptest.NewRequest(http.MethodPost, "/api/echo", strings.NewReader(`{"message":"ok"} {"message":"two"}`))
	req2.Header.Set("X-Request-Id", "req-trailing")
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, req2)
	assertErrorEnvelope(t, rec2, http.StatusBadRequest, "bad_request", "", "req-trailing")

	// Empty body rejected
	req3 := httptest.NewRequest(http.MethodPost, "/api/echo", strings.NewReader(``))
	req3.Header.Set("X-Request-Id", "req-empty")
	rec3 := httptest.NewRecorder()
	r.ServeHTTP(rec3, req3)
	assertErrorEnvelope(t, rec3, http.StatusBadRequest, "bad_request", "", "req-empty")

	// Oversized body rejected with 413
	huge := `{"message":"` + strings.Repeat("a", 128) + `"}`
	req4 := httptest.NewRequest(http.MethodPost, "/api/echo", bytes.NewBufferString(huge))
	req4.Header.Set("X-Request-Id", "req-big")
	rec4 := httptest.NewRecorder()
	r.ServeHTTP(rec4, req4)
	assertErrorEnvelope(t, rec4, http.StatusRequestEntityTooLarge, "payload_too_large", "", "req-big")
}

func TestErrorConstructorsAndEnvelope(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   string
		msg    string
	}{
		{"unauthorized", ErrUnauthorized("no auth"), http.StatusUnauthorized, "unauthorized", "no auth"},
		{"forbidden", ErrForbidden("denied"), http.StatusForbidden, "forbidden", "denied"},
		{"not_found", ErrNotFound("missing"), http.StatusNotFound, "not_found", "missing"},
		{"bad_request", ErrBadRequest("bad"), http.StatusBadRequest, "bad_request", "bad"},
		{"conflict", ErrConflict("exists"), http.StatusConflict, "conflict", "exists"},
		{"internal", ErrInternal("boom"), http.StatusInternalServerError, "internal", "boom"},
		{"raw_error_masked", errors.New("secret db password"), http.StatusInternalServerError, "internal", "internal server error"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRouter(RouterOptions{})
			Handle(r, http.MethodGet, "/api/fail", func(ctx context.Context, _ Empty) (Empty, error) {
				return Empty{}, tc.err
			})
			req := httptest.NewRequest(http.MethodGet, "/api/fail", nil)
			req.Header.Set("X-Request-Id", "req-"+tc.name)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			assertErrorEnvelope(t, rec, tc.status, tc.code, tc.msg, "req-"+tc.name)
		})
	}

	// Unmatched route returns uniform 404 envelope
	r := NewRouter(RouterOptions{})
	req := httptest.NewRequest(http.MethodGet, "/does-not-exist", nil)
	req.Header.Set("X-Request-Id", "req-404")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	assertErrorEnvelope(t, rec, http.StatusNotFound, "not_found", "route not found", "req-404")
}

func TestGenerateTypeScriptClientDeterministic(t *testing.T) {
	r1 := NewRouter(RouterOptions{})
	Handle(r1, http.MethodPost, "/api/echo", func(ctx context.Context, req echoReq) (echoResp, error) {
		return echoResp{}, nil
	}, WithName("echo"))
	Handle(r1, http.MethodGet, "/api/health", func(ctx context.Context, _ Empty) (healthResp, error) {
		return healthResp{}, nil
	}, WithPublic())
	Handle(r1, http.MethodPost, "/api/node", func(ctx context.Context, req nestedNode) (nestedNode, error) {
		return req, nil
	}, WithScope("write"))

	// Register same routes in reverse order
	r2 := NewRouter(RouterOptions{})
	Handle(r2, http.MethodPost, "/api/node", func(ctx context.Context, req nestedNode) (nestedNode, error) {
		return req, nil
	}, WithScope("write"))
	Handle(r2, http.MethodGet, "/api/health", func(ctx context.Context, _ Empty) (healthResp, error) {
		return healthResp{}, nil
	}, WithPublic())
	Handle(r2, http.MethodPost, "/api/echo", func(ctx context.Context, req echoReq) (echoResp, error) {
		return echoResp{}, nil
	}, WithName("echo"))

	ts1 := r1.GenerateTypeScriptClient()
	ts2 := r2.GenerateTypeScriptClient()

	if ts1 != ts2 {
		t.Fatalf("expected deterministic output regardless of registration order\n--- ts1 ---\n%s\n--- ts2 ---\n%s", ts1, ts2)
	}

	requiredSnippets := []string{
		"export interface ApiErrorBody",
		"export interface ApiErrorEnvelope",
		"export class ApiError extends Error",
		"export interface echoReq",
		"export interface echoResp",
		"export interface healthResp",
		"export interface nestedNode",
		"tags?: Array<string>;",
		"meta?: Record<string, string>;",
		"next?: nestedNode | null;",
		"export const ROUTES = [",
		"export function createClient(",
		"echo(req: echoReq): Promise<echoResp>",
		"getApiHealth(): Promise<healthResp>",
		`return request<echoResp>("POST", "/api/echo", req);`,
	}
	for _, s := range requiredSnippets {
		if !strings.Contains(ts1, s) {
			t.Errorf("generated TS missing %q\n---\n%s", s, ts1)
		}
	}
	if strings.Contains(ts1, "Internal") {
		t.Errorf("generated TS should omit json:\"-\" field Internal\n---\n%s", ts1)
	}
}

func TestWildcardPathValueInAuthFunc(t *testing.T) {
	type itemKey struct{}
	var authItemID string

	r := NewRouter(RouterOptions{
		AuthFunc: func(r *http.Request, meta RouteMeta) (context.Context, error) {
			authItemID = r.PathValue("id")
			if authItemID == "" {
				return nil, ErrBadRequest("missing path param id in auth")
			}
			if authItemID == "forbidden-id" {
				return nil, ErrForbidden("access denied")
			}
			return context.WithValue(r.Context(), itemKey{}, authItemID), nil
		},
	})

	Handle(r, http.MethodGet, "/api/items/{id}", func(ctx context.Context, _ Empty) (echoResp, error) {
		id, _ := ctx.Value(itemKey{}).(string)
		return echoResp{Echoed: id, RequestID: RequestIDFromContext(ctx)}, nil
	}, WithName("getItem"))

	req := httptest.NewRequest(http.MethodGet, "/api/items/item-42", nil)
	req.Header.Set("X-Request-Id", "req-wild-1")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if authItemID != "item-42" {
		t.Fatalf("AuthFunc PathValue(id) = %q, want %q", authItemID, "item-42")
	}
	var resp echoResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Echoed != "item-42" {
		t.Fatalf("handler received id %q, want %q", resp.Echoed, "item-42")
	}

	// Forbidden wildcard value rejected by AuthFunc
	forbReq := httptest.NewRequest(http.MethodGet, "/api/items/forbidden-id", nil)
	forbReq.Header.Set("X-Request-Id", "req-wild-2")
	forbRec := httptest.NewRecorder()
	r.ServeHTTP(forbRec, forbReq)
	assertErrorEnvelope(t, forbRec, http.StatusForbidden, "forbidden", "access denied", "req-wild-2")
}

func TestPublicWildcardRoutePathValue(t *testing.T) {
	r := NewRouter(RouterOptions{
		AuthFunc: func(r *http.Request, meta RouteMeta) (context.Context, error) {
			return nil, ErrUnauthorized("should be bypassed for public route")
		},
	})

	Handle(r, http.MethodGet, "/api/public/items/{id}", func(ctx context.Context, _ Empty) (echoResp, error) {
		if got := PathValue(ctx, "missing"); got != "" {
			t.Errorf("PathValue(missing) = %q, want empty", got)
		}
		if got := PathValue(context.TODO(), "id"); got != "" {
			t.Errorf("PathValue(TODO, id) = %q, want empty", got)
		}
		return echoResp{
			Echoed:    PathValue(ctx, "id"),
			RequestID: RequestIDFromContext(ctx),
		}, nil
	}, WithName("getPublicItem"), WithPublic())

	req := httptest.NewRequest(http.MethodGet, "/api/public/items/pub-99", nil)
	req.Header.Set("X-Request-Id", "req-pub-wild")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp echoResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Echoed != "pub-99" || resp.RequestID != "req-pub-wild" {
		t.Fatalf("unexpected response: %+v", resp)
	}
}

func TestGenerateTypeScriptClientNonJSONErrorAndWildcardRoutes(t *testing.T) {
	r := NewRouter(RouterOptions{})
	Handle(r, http.MethodGet, "/api/items/{id}", func(ctx context.Context, _ Empty) (echoResp, error) {
		return echoResp{}, nil
	}, WithName("getItem"))
	Handle(r, http.MethodPut, "/api/orgs/{orgId}/items/{id}", func(ctx context.Context, req echoReq) (echoResp, error) {
		return echoResp{}, nil
	}, WithName("updateOrgItem"))

	ts := r.GenerateTypeScriptClient()

	requiredSnippets := []string{
		"try {",
		"envelope = JSON.parse(text) as Partial<ApiErrorEnvelope>;",
		"} catch {",
		`request_id: res.headers.get("X-Request-Id") ?? "",`,
		"throw new ApiError(res.status, errBody);",
		"return (text ? JSON.parse(text) : undefined) as Resp;",
		"getItem(id: string): Promise<echoResp>",
		"return request<echoResp>(\"GET\", `/api/items/${encodeURIComponent(id)}`);",
		"updateOrgItem(orgId: string, id: string, req: echoReq): Promise<echoResp>",
		"return request<echoResp>(\"PUT\", `/api/orgs/${encodeURIComponent(orgId)}/items/${encodeURIComponent(id)}`, req);",
	}
	for _, s := range requiredSnippets {
		if !strings.Contains(ts, s) {
			t.Errorf("generated TS missing %q\n---\n%s", s, ts)
		}
	}
}

func TestGenerateTypeScriptClientParamCollisionsAndExactEndRoutes(t *testing.T) {
	r := NewRouter(RouterOptions{})
	Handle(r, http.MethodPost, "/api/reqs/{req}", func(ctx context.Context, req echoReq) (echoResp, error) {
		return echoResp{}, nil
	}, WithName("postReqCollision"))
	Handle(r, http.MethodPost, "/api/reqs/{req}/{reqParam}", func(ctx context.Context, req echoReq) (echoResp, error) {
		return echoResp{}, nil
	}, WithName("postReqCollisionUnique"))
	Handle(r, http.MethodGet, "/api/helpers/{request}", func(ctx context.Context, _ Empty) (echoResp, error) {
		return echoResp{}, nil
	}, WithName("getRequestCollision"))
	Handle(r, http.MethodGet, "/api/kw/{default}/{class}", func(ctx context.Context, _ Empty) (echoResp, error) {
		return echoResp{}, nil
	}, WithName("getKeywordCollision"))
	Handle(r, http.MethodGet, "/docs/{$}", func(ctx context.Context, _ Empty) (echoResp, error) {
		return echoResp{}, nil
	}, WithName("getDocsRoot"))
	Handle(r, http.MethodGet, "/docs/{id}/{$}", func(ctx context.Context, _ Empty) (echoResp, error) {
		return echoResp{}, nil
	}, WithName("getDocExact"))

	ts := r.GenerateTypeScriptClient()

	requiredSnippets := []string{
		"postReqCollision(reqParam: string, req: echoReq): Promise<echoResp>",
		"return request<echoResp>(\"POST\", `/api/reqs/${encodeURIComponent(reqParam)}`, req);",
		"postReqCollisionUnique(reqParam: string, reqParamParam: string, req: echoReq): Promise<echoResp>",
		"return request<echoResp>(\"POST\", `/api/reqs/${encodeURIComponent(reqParam)}/${encodeURIComponent(reqParamParam)}`, req);",
		"getRequestCollision(requestParam: string): Promise<echoResp>",
		"return request<echoResp>(\"GET\", `/api/helpers/${encodeURIComponent(requestParam)}`);",
		"getKeywordCollision(defaultParam: string, classParam: string): Promise<echoResp>",
		"return request<echoResp>(\"GET\", `/api/kw/${encodeURIComponent(defaultParam)}/${encodeURIComponent(classParam)}`);",
		"getDocsRoot(): Promise<echoResp>",
		`return request<echoResp>("GET", "/docs/");`,
		"getDocExact(id: string): Promise<echoResp>",
		"return request<echoResp>(\"GET\", `/docs/${encodeURIComponent(id)}/`);",
	}
	for _, s := range requiredSnippets {
		if !strings.Contains(ts, s) {
			t.Errorf("generated TS missing %q\n---\n%s", s, ts)
		}
	}
	clientIdx := strings.Index(ts, "export function createClient(")
	if clientIdx == -1 {
		t.Fatalf("generated TS missing createClient function")
	}
	if strings.Contains(ts[clientIdx:], "{$}") {
		t.Errorf("generated TS client URL expressions must strip trailing {$}\n---\n%s", ts[clientIdx:])
	}
}

func TestConcurrentRequestsRace(t *testing.T) {
	var mu sync.Mutex
	seen := make(map[string]int)

	r := NewRouter(RouterOptions{
		TelemetryFunc: func(ev TelemetryEvent) {
			mu.Lock()
			seen[ev.RequestID]++
			mu.Unlock()
		},
	})
	Handle(r, http.MethodPost, "/api/echo", func(ctx context.Context, req echoReq) (echoResp, error) {
		return echoResp{Echoed: req.Message, RequestID: RequestIDFromContext(ctx)}, nil
	})

	const n = 32
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/echo", strings.NewReader(`{"message":"hi"}`))
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("expected 200, got %d", rec.Code)
			}
		}()
	}
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != n {
		t.Fatalf("expected %d distinct request IDs in telemetry, got %d", n, len(seen))
	}
}

func assertErrorEnvelope(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode, wantMsg, wantReqID string) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, wantStatus, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	if gotID := rec.Header().Get("X-Request-Id"); gotID != wantReqID {
		t.Fatalf("header X-Request-Id = %q, want %q", gotID, wantReqID)
	}
	var env ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("failed to decode error envelope: %v (body=%s)", err, rec.Body.String())
	}
	if env.Error.Code != wantCode {
		t.Fatalf("error.code = %q, want %q", env.Error.Code, wantCode)
	}
	if wantMsg != "" && env.Error.Message != wantMsg {
		t.Fatalf("error.message = %q, want %q", env.Error.Message, wantMsg)
	}
	if env.Error.RequestID != wantReqID {
		t.Fatalf("error.request_id = %q, want %q", env.Error.RequestID, wantReqID)
	}
}
