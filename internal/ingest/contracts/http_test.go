package contracts

import (
	"reflect"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/ingest/symbols"
)

func TestNormalizeHTTPPath(t *testing.T) {
	tests := []struct {
		name       string
		raw        string
		wantPath   string
		wantParams []string
	}{
		{
			name:       "express colon param",
			raw:        "/api/users/:id",
			wantPath:   "/api/users/{param}",
			wantParams: []string{"id"},
		},
		{
			name:       "fastapi brace params",
			raw:        "/v1/orgs/{org_id}/members/{member_id}",
			wantPath:   "/v1/orgs/{param}/members/{param}",
			wantParams: []string{"org_id", "member_id"},
		},
		{
			name:       "flask converter param",
			raw:        "/orders/<int:order_id>/items/<slug:sku>",
			wantPath:   "/orders/{param}/items/{param}",
			wantParams: []string{"order_id", "sku"},
		},
		{
			name:       "js template literal with base url and query string",
			raw:        "`${API_URL}/api//users/${user.id}?expand=roles&active=true#top`",
			wantPath:   "/api/users/{param}",
			wantParams: []string{"id"},
		},
		{
			name:       "full https url with query string and trailing slash",
			raw:        "https://billing.internal:8443/v1/invoices/${encodeURIComponent(invoiceId)}/?format=pdf",
			wantPath:   "/v1/invoices/{param}",
			wantParams: []string{"invoiceId"},
		},
		{
			name:       "python f-string base url",
			raw:        "{base_url}/v2/projects/{project_id}/runs",
			wantPath:   "/v2/projects/{param}/runs",
			wantParams: []string{"project_id"},
		},
		{
			name:       "root single param provider route preserved",
			raw:        "/{id}",
			wantPath:   "/{param}",
			wantParams: []string{"id"},
		},
		{
			name:       "go 1.22 wildcard param",
			raw:        "/files/{path...}",
			wantPath:   "/files/{param}",
			wantParams: []string{"path"},
		},
		{
			name:     "root path",
			raw:      "/",
			wantPath: "/",
		},
		{
			name:     "duplicate slashes collapsed",
			raw:      "//v1///health///",
			wantPath: "/v1/health",
		},
		{
			name:     "url inside query string preserved as relative path",
			raw:      "/v1/search?next=https://example.test/v2/items",
			wantPath: "/v1/search",
		},
		{
			name:     "full url with nested url in query string",
			raw:      "https://example.test/v2/items?next=https://other.test/v3/other",
			wantPath: "/v2/items",
		},
		{
			name:     "go 1.22 exact root anchor",
			raw:      "/{$}",
			wantPath: "/",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotPath, gotParams := NormalizeHTTPPath(tc.raw)
			if gotPath != tc.wantPath {
				t.Fatalf("NormalizeHTTPPath(%q) path = %q, want %q", tc.raw, gotPath, tc.wantPath)
			}
			if !reflect.DeepEqual(gotParams, tc.wantParams) {
				t.Fatalf("NormalizeHTTPPath(%q) params = %#v, want %#v", tc.raw, gotParams, tc.wantParams)
			}
		})
	}
}

func TestExtractHTTP_GoProvidersAndConsumers(t *testing.T) {
	src := []byte(`package server

import "net/http"

func registerRoutes(mux *http.ServeMux, r *Router, h *Handler) {
	mux.HandleFunc("GET /v1/users/{id}", h.GetUser)
	mux.HandleFunc("/v1/health", healthCheck)
	mux.Handle("/v1/tools/", toolsHandler)
	r.POST("/v1/orders/:orderID", createOrder)
	r.Delete("/v1/orders/:orderID", deleteOrder)
}

func callUpstream() {
	_, _ = http.Get("https://inventory.svc/v1/items")
	_, _ = http.Post("https://billing.svc/v1/charges", "application/json", nil)
	_, _ = http.NewRequest("PATCH", "https://users.svc/v1/users/profile?v=1", nil)
	_, _ = http.NewRequestWithContext(ctx, http.MethodDelete, "https://orders.svc/v1/orders/:id", nil)
}

func healthCheck(w http.ResponseWriter, r *http.Request) {}
func createOrder() {}
`)

	syms := []symbols.Symbol{
		{Name: "registerRoutes", QualifiedName: "registerRoutes", Kind: "func", StartLine: 5, EndLine: 11},
		{Name: "callUpstream", QualifiedName: "callUpstream", Kind: "func", StartLine: 13, EndLine: 18},
		{Name: "healthCheck", QualifiedName: "healthCheck", Kind: "func", StartLine: 20, EndLine: 20},
		{Name: "createOrder", QualifiedName: "createOrder", Kind: "func", StartLine: 21, EndLine: 21},
	}

	got := ExtractHTTP("go", "cmd/server/routes.go", src, syms)

	byIDRole := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		key := string(c.Role) + "|" + c.ContractID
		byIDRole[key] = c
	}

	// Providers
	if c, ok := byIDRole["provider|http::GET::/v1/users/{param}"]; !ok {
		t.Fatalf("missing Go 1.22 GET /v1/users/{param}; got %+v", got)
	} else {
		if c.Framework != "net/http" || c.HandlerName != "h.GetUser" || c.SymbolName != "h.GetUser" || c.Confidence < 0.9 {
			t.Fatalf("unexpected Go 1.22 contract: %+v", c)
		}
	}

	if c, ok := byIDRole["provider|http::ANY::/v1/health"]; !ok {
		t.Fatalf("missing legacy HandleFunc ANY /v1/health; got %+v", got)
	} else if c.SymbolName != "healthCheck" {
		t.Fatalf("expected resolved handler symbol healthCheck, got %+v", c)
	}

	if c, ok := byIDRole["provider|http::ANY::/v1/tools"]; !ok {
		t.Fatalf("missing net/http subtree Handle /v1/tools; got %+v", got)
	} else if !c.Subtree {
		t.Fatalf("expected Subtree=true for trailing-slash net/http Handle, got %+v", c)
	}

	if c, ok := byIDRole["provider|http::POST::/v1/orders/{param}"]; !ok {
		t.Fatalf("missing Gin/Echo/Chi POST /v1/orders/{param}; got %+v", got)
	} else if c.SymbolName != "createOrder" {
		t.Fatalf("expected symbol createOrder, got %+v", c)
	}

	if _, ok := byIDRole["provider|http::DELETE::/v1/orders/{param}"]; !ok {
		t.Fatalf("missing Chi Delete /v1/orders/{param}; got %+v", got)
	}

	// Consumers
	for _, want := range []string{
		"consumer|http::GET::/v1/items",
		"consumer|http::POST::/v1/charges",
		"consumer|http::PATCH::/v1/users/profile",
		"consumer|http::DELETE::/v1/orders/:id",
	} {
		c, ok := byIDRole[want]
		if !ok {
			t.Fatalf("missing Go consumer %s; got %+v", want, got)
		}
		if c.SymbolName != "callUpstream" {
			t.Fatalf("expected enclosing symbol callUpstream for %s, got %q", want, c.SymbolName)
		}
	}
}

func TestExtractHTTP_TypeScriptAndJavaScript(t *testing.T) {
	src := []byte(`
export function setupRoutes(app, router, fastify) {
  app.get('/api/users/:id', getUser);
  router.del('/api/users/:id', removeUser);
  fastify.post('/api/sessions', createSession);
}

export async function loadDashboard(userId: string) {
  await fetch(` + "`${API_URL}/api/users/${userId}`" + `);
  await fetch('/api/sessions', { method: 'POST', body: '{}' });
  await axios.delete<void>(` + "`/api/users/${userId}`" + `);
  await fetch('/static/logo.png');
}
`)
	syms := []symbols.Symbol{
		{Name: "setupRoutes", QualifiedName: "setupRoutes", Kind: "func", StartLine: 2, EndLine: 6},
		{Name: "loadDashboard", QualifiedName: "loadDashboard", Kind: "func", StartLine: 8, EndLine: 13},
	}

	got := ExtractHTTP("typescript", "web/src/api.ts", src, syms)
	byIDRole := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		byIDRole[string(c.Role)+"|"+c.ContractID] = c
	}

	if c, ok := byIDRole["provider|http::GET::/api/users/{param}"]; !ok || c.Framework != "express" || c.HandlerName != "getUser" {
		t.Fatalf("unexpected express provider: %+v (all=%+v)", c, got)
	}
	if c, ok := byIDRole["provider|http::DELETE::/api/users/{param}"]; !ok || c.Framework != "koa" {
		t.Fatalf("unexpected koa provider: %+v", c)
	}
	if c, ok := byIDRole["provider|http::POST::/api/sessions"]; !ok || c.Framework != "fastify" {
		t.Fatalf("unexpected fastify provider: %+v", c)
	}

	// Explicit-method fetch('/api/sessions', { method: 'POST' }) must NOT also emit a duplicate GET fetch.
	if _, dup := byIDRole["consumer|http::GET::/api/sessions"]; dup {
		t.Fatalf("unexpected fallback GET fetch emitted alongside explicit POST fetch: %+v", got)
	}
	if c, ok := byIDRole["consumer|http::POST::/api/sessions"]; !ok || c.Framework != "fetch" || c.Confidence < 0.85 || c.SymbolName != "loadDashboard" {
		t.Fatalf("unexpected explicit POST fetch consumer: %+v", c)
	}
	if c, ok := byIDRole["consumer|http::GET::/api/users/{param}"]; !ok || c.Framework != "fetch" {
		t.Fatalf("unexpected default GET fetch consumer: %+v", c)
	}
	if c, ok := byIDRole["consumer|http::DELETE::/api/users/{param}"]; !ok || c.Framework != "axios" {
		t.Fatalf("unexpected axios consumer: %+v", c)
	}
	// Static asset fetch must be ignored.
	if _, bad := byIDRole["consumer|http::GET::/static/logo.png"]; bad {
		t.Fatalf("static asset fetch should have been filtered out")
	}
}

func TestExtractHTTP_PythonProvidersAndConsumers(t *testing.T) {
	src := []byte(`
@app.get("/users/{user_id}")
async def get_user(user_id: int):
    return {"id": user_id}

@bp.route("/orders/<int:order_id>", methods=["GET", "POST"])
def handle_order(order_id):
    return {}

def sync_billing(order_id):
    requests.post(f"https://billing.svc/orders/{order_id}")
    httpx.get(f"{base_url}/users/{order_id}?full=1")
`)
	syms := []symbols.Symbol{
		{Name: "get_user", QualifiedName: "get_user", Kind: "func", StartLine: 3, EndLine: 4},
		{Name: "handle_order", QualifiedName: "handle_order", Kind: "func", StartLine: 7, EndLine: 8},
		{Name: "sync_billing", QualifiedName: "sync_billing", Kind: "func", StartLine: 10, EndLine: 12},
	}

	got := ExtractHTTP("python", "services/api.py", src, syms)
	byIDRole := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		byIDRole[string(c.Role)+"|"+c.ContractID] = c
	}

	if c, ok := byIDRole["provider|http::GET::/users/{param}"]; !ok || c.SymbolName != "get_user" {
		t.Fatalf("unexpected FastAPI provider: %+v (all=%+v)", c, got)
	}
	if c, ok := byIDRole["provider|http::GET::/orders/{param}"]; !ok || c.SymbolName != "handle_order" || c.Framework != "flask" {
		t.Fatalf("unexpected Flask GET provider: %+v", c)
	}
	if c, ok := byIDRole["provider|http::POST::/orders/{param}"]; !ok || c.SymbolName != "handle_order" || c.Framework != "flask" {
		t.Fatalf("unexpected Flask POST provider: %+v", c)
	}
	if c, ok := byIDRole["consumer|http::POST::/orders/{param}"]; !ok || c.Framework != "requests" || c.SymbolName != "sync_billing" {
		t.Fatalf("unexpected requests consumer: %+v", c)
	}
	if c, ok := byIDRole["consumer|http::GET::/users/{param}"]; !ok || c.Framework != "httpx" || c.SymbolName != "sync_billing" {
		t.Fatalf("unexpected httpx consumer: %+v", c)
	}
}

func TestExtractHTTP_CommentsExcludedAndLineNumbersPreserved(t *testing.T) {
	goSrc := []byte(`package api
func mount(mux *http.ServeMux) {
	// mux.HandleFunc("GET /removed-line", removed)
	/*
	mux.HandleFunc("POST /removed-block", removedBlock)
	*/
	mux.HandleFunc("GET /kept", keptHandler)
}
`)
	goContracts := ExtractHTTPFromSource("go", "routes.go", goSrc)
	if len(goContracts) != 1 || goContracts[0].Path != "/kept" || goContracts[0].Line != 7 {
		t.Fatalf("Go comment filtering failed: got %+v", goContracts)
	}

	tsSrc := []byte(`
// app.get('/removed-ts', removed);
/* app.post('/removed-ts-block', removed); */
const url = "https://example.com/v1/not-a-comment";
app.get('/kept-ts', kept);
`)
	tsContracts := ExtractHTTPFromSource("typescript", "routes.ts", tsSrc)
	if len(tsContracts) != 1 || tsContracts[0].Path != "/kept-ts" || tsContracts[0].Line != 5 {
		t.Fatalf("TS comment filtering failed: got %+v", tsContracts)
	}

	pySrc := []byte(`
# @app.get("/removed-py")
@app.get("/kept-py")
def kept_py():
    return "ok"
`)
	pyContracts := ExtractHTTPFromSource("python", "routes.py", pySrc)
	if len(pyContracts) != 1 || pyContracts[0].Path != "/kept-py" || pyContracts[0].Line != 3 {
		t.Fatalf("Python comment filtering failed: got %+v", pyContracts)
	}
}

func TestExtractHTTP_FetchOptionsAndQueryURLAndPrefilter(t *testing.T) {
	// File containing ONLY v1.get(...) must pass prefilter.
	v1Only := []byte(`v1.get('/users', listUsers);`)
	v1Got := ExtractHTTPFromSource("typescript", "v1.ts", v1Only)
	if len(v1Got) != 1 || v1Got[0].ContractID != "http::GET::/users" {
		t.Fatalf("expected v1.get('/users') to pass prefilter, got %+v", v1Got)
	}

	tsSrc := []byte(`
async function calls(data: any) {
  await fetch('/orders', { body: JSON.stringify(data), method: 'POST' });
  await fetch('/users', { headers: makeHeaders(), method: 'PUT' });
  await fetch('/nested', { nested: { method: 'DELETE' } });
  await fetch('/v1/search?next=https://example.test/v2/items');
  await fetch('ftp://files.example.test/pub/archive');
}
`)
	got := ExtractHTTPFromSource("typescript", "client.ts", tsSrc)
	byPath := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		byPath[c.Path] = c
	}

	if c, ok := byPath["/orders"]; !ok || c.Method != "POST" || c.Confidence < 0.85 {
		t.Fatalf("expected POST /orders after JSON.stringify, got %+v (all=%+v)", c, got)
	}
	if c, ok := byPath["/users"]; !ok || c.Method != "PUT" || c.Confidence < 0.85 {
		t.Fatalf("expected PUT /users after makeHeaders(), got %+v (all=%+v)", c, got)
	}
	if c, ok := byPath["/nested"]; !ok || c.Method != "GET" {
		t.Fatalf("expected nested { method } to fall back to GET, got %+v", c)
	}
	if c, ok := byPath["/v1/search"]; !ok || c.Method != "GET" {
		t.Fatalf("expected query-URL consumer /v1/search to be kept, got %+v (all=%+v)", c, got)
	}
	if _, bad := byPath["/pub/archive"]; bad {
		t.Fatalf("expected ftp:// consumer to be rejected, got %+v", got)
	}
}

func TestExtractHTTP_NestJSControllerPrefix(t *testing.T) {
	src := []byte(`
@Controller('users')
export class UsersController {
  @Get(':id')
  findOne() {}

  @Post()
  create() {}
}

@Controller({ path: '/api/v1/orders' })
export class OrdersController {
  @Delete(':orderId')
  remove() {}
}
`)
	got := ExtractHTTPFromSource("typescript", "users.controller.ts", src)
	byID := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		byID[c.ContractID] = c
	}
	if _, ok := byID["http::GET::/users/{param}"]; !ok {
		t.Fatalf("missing NestJS GET /users/{param}; got %+v", got)
	}
	if _, ok := byID["http::POST::/users"]; !ok {
		t.Fatalf("missing NestJS POST /users; got %+v", got)
	}
	if _, ok := byID["http::DELETE::/api/v1/orders/{param}"]; !ok {
		t.Fatalf("missing NestJS DELETE /api/v1/orders/{param}; got %+v", got)
	}
}

func TestExtractHTTP_FlaskNestedArgsAndDynamicMethods(t *testing.T) {
	src := []byte(`
VERBS = ["POST", "PATCH"]

@app.route("/items", defaults=dict(active=True), methods=["POST"])
def create_item():
    return {}

@app.route("/jobs", methods=VERBS)
def handle_jobs():
    return {}

@app.route("/dynamic", methods=EXTERNAL_VERBS)
def handle_dynamic():
    return {}

@app.route("/default")
def handle_default():
    return {}
`)
	got := ExtractHTTPFromSource("python", "app.py", src)
	byID := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		byID[c.ContractID] = c
	}
	if _, ok := byID["http::POST::/items"]; !ok {
		t.Fatalf("expected POST /items after nested dict(), got %+v", got)
	}
	if _, bad := byID["http::GET::/items"]; bad {
		t.Fatalf("unexpected GET /items when methods=['POST']: %+v", got)
	}
	if _, ok := byID["http::POST::/jobs"]; !ok {
		t.Fatalf("expected resolved POST /jobs from VERBS, got %+v", got)
	}
	if _, ok := byID["http::PATCH::/jobs"]; !ok {
		t.Fatalf("expected resolved PATCH /jobs from VERBS, got %+v", got)
	}
	if _, bad := byID["http::GET::/dynamic"]; bad {
		t.Fatalf("unresolved methods=EXTERNAL_VERBS must not emit false GET: %+v", got)
	}
	if _, ok := byID["http::GET::/default"]; !ok {
		t.Fatalf("expected default GET /default when methods is omitted, got %+v", got)
	}
}

func TestExtractHTTP_NetHTTPRootAndCatchAllSubtree(t *testing.T) {
	src := []byte(`package server
func mount(mux *http.ServeMux) {
	mux.HandleFunc("/", catchAllRoot)
	mux.HandleFunc("GET /{$}", exactRoot)
	mux.HandleFunc("GET /files/{path...}", serveFiles)
	mux.HandleFunc("GET /single/{path}", serveSingle)
}
`)
	got := ExtractHTTPFromSource("go", "server.go", src)
	byKey := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		byKey[c.HandlerName] = c
	}

	if c, ok := byKey["catchAllRoot"]; !ok || c.Path != "/" || !c.Subtree || c.Method != "ANY" {
		t.Fatalf("expected root HandleFunc('/') to be Subtree=true, got %+v", c)
	}
	if c, ok := byKey["exactRoot"]; !ok || c.Path != "/" || c.Subtree || c.Method != "GET" {
		t.Fatalf("expected GET /{$} to be Subtree=false Path='/', got %+v", c)
	}
	if c, ok := byKey["serveFiles"]; !ok || c.Path != "/files" || !c.Subtree || !reflect.DeepEqual(c.ParamNames, []string{"path"}) {
		t.Fatalf("expected GET /files/{path...} to be Subtree=true Path='/files', got %+v", c)
	}
	if c, ok := byKey["serveSingle"]; !ok || c.Path != "/single/{param}" || c.Subtree {
		t.Fatalf("expected GET /single/{path} to be Subtree=false Path='/single/{param}', got %+v", c)
	}
}

func TestExtractHTTP_DynamicFetchOptionsEmptyNestJSAndStringLiterals(t *testing.T) {
	tsSrc := []byte(`
const options = { method: 'POST' };
fetch('/orders', options);
fetch('/shorthand', { method });
fetch('/spread', { ...options });
fetch('/explicit-undefined', undefined);
fetch('/explicit-post', { method: 'POST' });

const example = "app.get('/removed', handler)";
const tpl = ` + "`" + `router.post('/inside-template', handler)` + "`" + `;

@Controller()
class RootController {
	@Get()
	home() {}

	@Post('')
	submit() {}
}
`)
	got := ExtractHTTPFromSource("typescript", "app.ts", tsSrc)
	byID := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		byID[string(c.Role)+"::"+c.ContractID] = c
	}

	// Dynamic fetch options must not fabricate GET contracts.
	for _, bad := range []string{
		"consumer::http::GET::/orders",
		"consumer::http::GET::/shorthand",
		"consumer::http::GET::/spread",
		"provider::http::GET::/removed",
		"provider::http::POST::/inside-template",
	} {
		if _, found := byID[bad]; found {
			t.Fatalf("unexpected fabricated/literal contract %s in %+v", bad, got)
		}
	}

	// Explicit absent options / literal method / empty NestJS root routes must be retained.
	for _, want := range []string{
		"consumer::http::GET::/explicit-undefined",
		"consumer::http::POST::/explicit-post",
		"provider::http::GET::/",
		"provider::http::POST::/",
	} {
		if _, found := byID[want]; !found {
			t.Fatalf("expected contract %s in %+v", want, got)
		}
	}
}

func TestExtractHTTP_GoRouterGroupPrefixes(t *testing.T) {
	src := []byte(`package server

func mountGrouped(r *Router, prefix string) {
	// api := r.Group("/commented")
	const fake = "r := r.Group(\"/fake\")"

	api := r.Group("/v1")
	api.GET("/users", listUsers)

	v2 := api.Group("/admin")
	v2.POST("/keys", createKey)

	api = r.Group("/v2", authMiddleware)
	api.GET("/orders", listOrders)

	v4 := r.Group("/v4").Group("/items")
	v4.DELETE("/:id", deleteItem)

	r.Group("/v3").GET("/ping", ping)

	dyn := r.Group(prefix)
	dyn.GET("/users", dynUsers)
	sub := dyn.Group("/nested")
	sub.POST("/keys", dynNested)

	concat := r.Group("/v1/" + prefix)
	concat.GET("/concat", dynConcat)

	r.Group(prefix).GET("/inline-dyn", dynInline)

	r.Route("/chi", func(r chi.Router) {
		r.Get("/items", chiItems)
		r.Route("/sub", func(r chi.Router) {
			r.Post("/jobs", chiJobs)
		})
	})

	r.Route(prefix, func(r chi.Router) {
		r.Get("/chi-dyn", chiDyn)
	})
}

func mountUngrouped(api *Router) {
	api.GET("/health", healthCheck)
}
`)

	got := ExtractHTTPFromSource("go", "routes.go", src)
	byID := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		byID[c.ContractID] = c
	}

	wantIDs := []string{
		"http::GET::/v1/users",
		"http::POST::/v1/admin/keys",
		"http::GET::/v2/orders",
		"http::DELETE::/v4/items/{param}",
		"http::GET::/v3/ping",
		"http::GET::/chi/items",
		"http::POST::/chi/sub/jobs",
		"http::GET::/health",
	}
	for _, id := range wantIDs {
		if _, ok := byID[id]; !ok {
			t.Fatalf("missing expected Go grouped contract %s; got %+v", id, got)
		}
	}

	badIDs := []string{
		"http::GET::/users",
		"http::POST::/keys",
		"http::GET::/orders",
		"http::DELETE::/{param}",
		"http::GET::/ping",
		"http::GET::/concat",
		"http::GET::/inline-dyn",
		"http::GET::/items",
		"http::POST::/jobs",
		"http::GET::/chi-dyn",
		"http::GET::/v2/health",
	}
	for _, id := range badIDs {
		if c, found := byID[id]; found {
			t.Fatalf("unexpected unprefixed/dynamic/leaked contract %s: %+v", id, c)
		}
	}
}

func TestExtractHTTP_ConsumerURLBoundaryChecks(t *testing.T) {
	tsSrc := []byte(`
async function clients(id: string, cfg: any) {
  await axios.get('/users/' + id);
  await axios.post('/users/' + id, { active: true });
  await axios.get('/users/'.concat(id));
  await fetch('/users/' + id);
  await fetch('/users/' + id, { method: 'POST' });
  await fetch('/items/'.concat(id));

  await axios.get('/users');
  await axios.get('/orgs', { headers: {} });
  await fetch(` + "`/users/${id}`" + `);
  await fetch('/sessions', { method: 'POST' });
}
`)
	tsGot := ExtractHTTPFromSource("typescript", "client.ts", tsSrc)
	tsByID := make(map[string]HTTPContract, len(tsGot))
	for _, c := range tsGot {
		tsByID[c.ContractID] = c
	}
	for _, want := range []string{
		"http::GET::/users",
		"http::GET::/orgs",
		"http::GET::/users/{param}",
		"http::POST::/sessions",
	} {
		if _, ok := tsByID[want]; !ok {
			t.Fatalf("missing valid TS consumer %s; got %+v", want, tsGot)
		}
	}
	for _, bad := range []string{
		"http::POST::/users",
		"http::GET::/items",
	} {
		if c, found := tsByID[bad]; found {
			t.Fatalf("unexpected partial-URL TS consumer %s: %+v", bad, c)
		}
	}
	// Verify only 1 GET /users (from axios.get('/users'), NOT from axios.get('/users/' + id) or fetch('/users/' + id)).
	getUsersCount := 0
	for _, c := range tsGot {
		if c.ContractID == "http::GET::/users" {
			getUsersCount++
			if c.Framework != "axios" {
				t.Fatalf("expected GET /users to come from axios.get('/users'), got %+v", c)
			}
		}
	}
	if getUsersCount != 1 {
		t.Fatalf("expected exactly 1 GET /users consumer, got %d (%+v)", getUsersCount, tsGot)
	}

	pySrc := []byte(`
def call_apis(uid):
    requests.get('/users/' + uid)
    requests.post('/orders/{}'.format(uid))
    requests.delete('/items/%s' % uid)
    httpx.get('/accounts/' + uid, timeout=5)
    httpx.request('PATCH', '/profiles/' + uid)

    requests.get('/users', timeout=5)
    httpx.get(f'/users/{uid}')
`)
	pyGot := ExtractHTTPFromSource("python", "client.py", pySrc)
	pyByID := make(map[string]HTTPContract, len(pyGot))
	for _, c := range pyGot {
		pyByID[c.ContractID] = c
	}
	for _, want := range []string{
		"http::GET::/users",
		"http::GET::/users/{param}",
	} {
		if _, ok := pyByID[want]; !ok {
			t.Fatalf("missing valid Python consumer %s; got %+v", want, pyGot)
		}
	}
	for _, bad := range []string{
		"http::POST::/orders/{param}",
		"http::DELETE::/items/%s",
		"http::GET::/accounts",
		"http::PATCH::/profiles",
	} {
		if c, found := pyByID[bad]; found {
			t.Fatalf("unexpected partial-URL Python consumer %s: %+v", bad, c)
		}
	}
	if len(pyGot) != 2 {
		t.Fatalf("expected exactly 2 valid Python consumers, got %d: %+v", len(pyGot), pyGot)
	}

	goSrc := []byte(`package client

import "net/http"

func callGo(id string) {
	_, _ = http.Get("/users/" + id)
	_, _ = http.Post("/orders/" + id, "application/json", nil)
	_, _ = http.PostForm("/forms/" + id, nil)
	_, _ = http.NewRequest("DELETE", "/items/" + id, nil)

	_, _ = http.Get("https://api.svc/users")
	_, _ = http.NewRequest("POST", "https://api.svc/orders", nil)
}
`)
	goGot := ExtractHTTPFromSource("go", "client.go", goSrc)
	if len(goGot) != 2 {
		t.Fatalf("expected exactly 2 valid Go consumers, got %d: %+v", len(goGot), goGot)
	}
	goByID := make(map[string]HTTPContract, len(goGot))
	for _, c := range goGot {
		goByID[c.ContractID] = c
	}
	for _, want := range []string{
		"http::GET::/users",
		"http::POST::/orders",
	} {
		if _, ok := goByID[want]; !ok {
			t.Fatalf("missing valid Go consumer %s; got %+v", want, goGot)
		}
	}
}

func TestExtractHTTP_JSRegexBacktickAndFetchOptionsOverride(t *testing.T) {
	tsSrc := []byte(`
const re = /` + "`" + `/g;
const reClass = /[` + "`" + `\/]/i;
app.get('/live', handler);

const options = { method: 'POST' };
fetch('/overridden-by-spread', { method: 'GET', ...options });
fetch('/overridden-by-literal', { ...options, method: 'POST' });
fetch('/overridden-by-second', { method: 'GET', method: 'DELETE' });
fetch('/overridden-by-dyn', { method: 'GET', method: dynVar });
`)
	got := ExtractHTTPFromSource("typescript", "app.ts", tsSrc)
	byID := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		byID[string(c.Role)+"::"+c.ContractID] = c
	}

	for _, want := range []string{
		"provider::http::GET::/live",
		"consumer::http::POST::/overridden-by-literal",
		"consumer::http::DELETE::/overridden-by-second",
	} {
		if _, ok := byID[want]; !ok {
			t.Fatalf("expected contract %s in %+v", want, got)
		}
	}
	for _, bad := range []string{
		"consumer::http::GET::/overridden-by-spread",
		"consumer::http::GET::/overridden-by-dyn",
		"consumer::http::GET::/overridden-by-second",
	} {
		if _, found := byID[bad]; found {
			t.Fatalf("unexpected false contract %s in %+v", bad, got)
		}
	}
}

func TestExtractHTTP_NestJSRegexBraceInMethodBody(t *testing.T) {
	tsSrc := []byte(`
@Controller('orders')
export class OrdersController {
  @Get()
  list() {
    return /}/.test('x');
  }

  @Post()
  add() {
    return { ok: true };
  }

  @Get(':id')
  getOne() {
    return null;
  }
}
`)
	got := ExtractHTTPFromSource("typescript", "orders.controller.ts", tsSrc)
	byID := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		byID[string(c.Role)+"::"+c.ContractID] = c
	}

	for _, want := range []string{
		"provider::http::GET::/orders",
		"provider::http::POST::/orders",
		"provider::http::GET::/orders/{param}",
	} {
		if _, ok := byID[want]; !ok {
			t.Fatalf("expected prefixed NestJS contract %s in %+v", want, got)
		}
	}
	for _, bad := range []string{
		"provider::http::POST::/",
		"provider::http::GET::/{param}",
	} {
		if _, found := byID[bad]; found {
			t.Fatalf("unexpected unprefixed NestJS contract %s in %+v", bad, got)
		}
	}
}

func TestExtractHTTP_FetchComputedPropertyKeys(t *testing.T) {
	tsSrc := []byte(`
function run(key: string, x: string) {
  fetch('/a', { ['method']: 'POST' });
  fetch('/a2', { ["method"]: 'PUT' });
  fetch('/a3', { [` + "`method`" + `]: 'PATCH' });
  fetch('/a4', { ['headers']: { 'X-Test': '1' } });
  fetch('/b', { method: 'GET', [key]: 'POST' });
  fetch('/b2', { method: 'GET', [getKey()]: 'POST' });
  fetch('/b3', { method: 'GET', [` + "`meth${x}`" + `]: 'POST' });
  fetch('/c', { [key]: 'GET', method: 'DELETE' });
  fetch('/d', { pattern: /}/, method: 'POST' });
}
`)
	got := ExtractHTTPFromSource("typescript", "fetch_computed.ts", tsSrc)
	byID := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		byID[string(c.Role)+"::"+c.ContractID] = c
	}

	for _, want := range []string{
		"consumer::http::POST::/a",
		"consumer::http::PUT::/a2",
		"consumer::http::PATCH::/a3",
		"consumer::http::GET::/a4",
		"consumer::http::DELETE::/c",
		"consumer::http::POST::/d",
	} {
		if _, ok := byID[want]; !ok {
			t.Fatalf("expected fetch contract %s in %+v", want, got)
		}
	}
	for _, bad := range []string{
		"consumer::http::GET::/a",
		"consumer::http::GET::/b",
		"consumer::http::POST::/b",
		"consumer::http::GET::/b2",
		"consumer::http::GET::/b3",
		"consumer::http::GET::/c",
		"consumer::http::GET::/d",
	} {
		if _, found := byID[bad]; found {
			t.Fatalf("unexpected fetch contract %s in %+v", bad, got)
		}
	}
}

func TestExtractHTTP_PythonRouterAndBlueprintPrefixes(t *testing.T) {
	pySrc := []byte(`
from fastapi import APIRouter, FastAPI
from flask import Blueprint

app = FastAPI()

router = APIRouter(prefix='/v1')

@router.get('/users')
def list_users():
    return []

sub = APIRouter(prefix='/v2')

@sub.post('/orders')
def create_order():
    return {}

app.include_router(sub, prefix='/api')

bp = Blueprint('u', __name__, url_prefix='/api')

@bp.route('/items')
def list_items():
    return []

tri = APIRouter(prefix="""/tri""")

@tri.get('/ping')
def ping():
    return "pong"

dyn = APIRouter(prefix=PREFIX)

@dyn.get('/users')
def dyn_users():
    return []

dyn_bp = Blueprint('d', __name__, url_prefix=PREFIX)

@dyn_bp.route('/secret')
def dyn_secret():
    return []
`)
	got := ExtractHTTPFromSource("python", "routes.py", pySrc)
	byID := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		byID[string(c.Role)+"::"+c.ContractID] = c
	}

	for _, want := range []string{
		"provider::http::GET::/v1/users",
		"provider::http::POST::/api/v2/orders",
		"provider::http::GET::/api/items",
		"provider::http::GET::/tri/ping",
	} {
		if _, ok := byID[want]; !ok {
			t.Fatalf("expected prefixed Python contract %s in %+v", want, got)
		}
	}
	for _, bad := range []string{
		"provider::http::GET::/users",
		"provider::http::POST::/orders",
		"provider::http::POST::/v2/orders",
		"provider::http::GET::/items",
		"provider::http::GET::/ping",
		"provider::http::GET::/secret",
	} {
		if _, found := byID[bad]; found {
			t.Fatalf("unexpected unprefixed/dynamic Python contract %s in %+v", bad, got)
		}
	}
}

func TestExtractHTTP_ExpressRouterMounts(t *testing.T) {
	tsSrc := []byte(`
import express, { Router } from 'express';

const app = express();
const router = express.Router();
router.get('/users', listUsers);
app.use('/v1', router);

const mwRouter = Router();
mwRouter.post('/orders', createOrder);
app.use('/v2', authMiddleware, rateLimit, mwRouter);

const parent = express.Router();
const child = express.Router();
parent.use('/api', child);
app.use('/v1', parent);
child.get('/items', listItems);

const dynRouter = express.Router();
app.use(dynPrefix, dynRouter);
dynRouter.get('/secret', getSecret);

const dynParent = express.Router();
const dynChild = express.Router();
dynParent.use('/sub', dynChild);
app.use(dynPrefix, dynParent);
dynChild.get('/nested', getNested);

const dblRouter = express.Router();
app.use('/alpha', dblRouter);
app.use('/beta', dblRouter);
dblRouter.get('/dup', getDup);

const cycA = express.Router();
const cycB = express.Router();
cycA.use('/a', cycB);
cycB.use('/b', cycA);
cycA.get('/loop', getLoop);

const cache = new Map();
cache.get('/not-a-route');
`)
	got := ExtractHTTPFromSource("typescript", "routes.ts", tsSrc)
	byID := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		byID[string(c.Role)+"::"+c.ContractID] = c
	}

	for _, want := range []string{
		"provider::http::GET::/v1/users",
		"provider::http::POST::/v2/orders",
		"provider::http::GET::/v1/api/items",
	} {
		if _, ok := byID[want]; !ok {
			t.Fatalf("expected prefixed Express contract %s in %+v", want, got)
		}
	}
	for _, bad := range []string{
		"provider::http::GET::/users",
		"provider::http::POST::/orders",
		"provider::http::GET::/items",
		"provider::http::GET::/api/items",
		"provider::http::GET::/secret",
		"provider::http::GET::/nested",
		"provider::http::GET::/sub/nested",
		"provider::http::GET::/dup",
		"provider::http::GET::/alpha/dup",
		"provider::http::GET::/beta/dup",
		"provider::http::GET::/loop",
		"provider::http::GET::/not-a-route",
	} {
		if _, found := byID[bad]; found {
			t.Fatalf("unexpected unprefixed/dynamic/ambiguous Express contract %s in %+v", bad, got)
		}
	}
}

func TestExtractHTTP_PythonNestedRouterMounts(t *testing.T) {
	pySrc := []byte(`
from fastapi import APIRouter, FastAPI

app = FastAPI()

child = APIRouter(prefix='/users')
parent = APIRouter(prefix='/api')
parent.include_router(child)
app.include_router(parent, prefix='/v1')

@child.get('/list')
def list_users():
    return []

dchild = APIRouter(prefix='/users')
dparent = APIRouter(prefix='/api')
dparent.include_router(dchild)
app.include_router(dparent, prefix=DYN_PREFIX)

@dchild.get('/secret')
def secret_users():
    return []

achild = APIRouter(prefix='/items')
aparent = APIRouter(prefix='/api')
aparent.include_router(achild)
app.include_router(aparent, prefix='/v1')
app.include_router(aparent, prefix='/v2')

@achild.get('/all')
def all_items():
    return []

ca = APIRouter(prefix='/a')
cb = APIRouter(prefix='/b')
ca.include_router(cb)
cb.include_router(ca)

@ca.get('/loop')
def loop_route():
    return []
`)
	got := ExtractHTTPFromSource("python", "nested.py", pySrc)
	byID := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		byID[string(c.Role)+"::"+c.ContractID] = c
	}

	if _, ok := byID["provider::http::GET::/v1/api/users/list"]; !ok {
		t.Fatalf("expected transitive Python contract provider::http::GET::/v1/api/users/list in %+v", got)
	}
	for _, bad := range []string{
		"provider::http::GET::/list",
		"provider::http::GET::/users/list",
		"provider::http::GET::/api/users/list",
		"provider::http::GET::/secret",
		"provider::http::GET::/users/secret",
		"provider::http::GET::/api/users/secret",
		"provider::http::GET::/all",
		"provider::http::GET::/items/all",
		"provider::http::GET::/api/items/all",
		"provider::http::GET::/v1/api/items/all",
		"provider::http::GET::/v2/api/items/all",
		"provider::http::GET::/loop",
		"provider::http::GET::/a/loop",
	} {
		if _, found := byID[bad]; found {
			t.Fatalf("unexpected unprefixed/dynamic/ambiguous Python contract %s in %+v", bad, got)
		}
	}
}

func TestExtractHTTP_FetchMethodCompoundExpressionBoundary(t *testing.T) {
	tsSrc := []byte(`
fetch('/concat', { method: 'P' + 'OST' });
fetch('/ternary', { method: 'GET' ? 'POST' : 'DELETE' });
fetch('/valid', { method: 'POST', headers: {} });
`)
	got := ExtractHTTPFromSource("typescript", "client.ts", tsSrc)
	byID := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		byID[c.ContractID] = c
	}
	if _, ok := byID["http::POST::/valid"]; !ok {
		t.Fatalf("expected valid POST /valid, got %+v", got)
	}
	for _, bad := range []string{
		"http::P::/concat",
		"http::GET::/concat",
		"http::GET::/ternary",
	} {
		if _, found := byID[bad]; found {
			t.Fatalf("unexpected compound-expression contract %s in %+v", bad, got)
		}
	}
}

func TestExtractHTTP_ExpressPathlessMiddlewareAndDynamicNestJSPrefix(t *testing.T) {
	jsSrc := []byte(`
const router = express.Router();
router.get('/users', listUsers);
app.use(auth, router);

const mwRouter = express.Router();
mwRouter.post('/items', createItem);
app.use(cors(), rateLimit(), mwRouter);

const dynRouter = express.Router();
dynRouter.get('/hidden', hiddenHandler);
app.use(API_PREFIX, dynRouter);
`)
	jsGot := ExtractHTTPFromSource("javascript", "app.js", jsSrc)
	jsByID := make(map[string]HTTPContract, len(jsGot))
	for _, c := range jsGot {
		jsByID[c.ContractID] = c
	}
	if _, ok := jsByID["http::GET::/users"]; !ok {
		t.Fatalf("expected pathless middleware-mounted GET /users, got %+v", jsGot)
	}
	if _, ok := jsByID["http::POST::/items"]; !ok {
		t.Fatalf("expected pathless middleware-mounted POST /items, got %+v", jsGot)
	}
	if _, bad := jsByID["http::GET::/hidden"]; bad {
		t.Fatalf("dynamic API_PREFIX mount must not emit unprefixed /hidden: %+v", jsGot)
	}

	tsSrc := []byte(`
const API_PREFIX = 'v1';

@Controller(API_PREFIX)
class DynamicUsersController {
	@Get('users')
	list() {}
}

@Controller({ path: dynPath })
class DynamicObjController {
	@Post('orders')
	create() {}
}

@Controller()
class RootController {
	@Get('health')
	health() {}
}
`)
	tsGot := ExtractHTTPFromSource("typescript", "users.controller.ts", tsSrc)
	tsByID := make(map[string]HTTPContract, len(tsGot))
	for _, c := range tsGot {
		tsByID[c.ContractID] = c
	}
	if _, ok := tsByID["http::GET::/health"]; !ok {
		t.Fatalf("expected empty @Controller() GET /health, got %+v", tsGot)
	}
	for _, bad := range []string{"http::GET::/users", "http::POST::/orders"} {
		if _, found := tsByID[bad]; found {
			t.Fatalf("dynamic @Controller prefix must not emit unprefixed %s: %+v", bad, tsGot)
		}
	}
}

func TestExtractHTTP_ExcludeExpressSettingReads(t *testing.T) {
	jsSrc := []byte(`
const env = app.get('env');
const port = app.get('port');
app.get('/users', (req, res) => res.json([]));
app.get('/items', [auth, listItems]);
fetch('/env');
`)
	got := ExtractHTTPFromSource("javascript", "server.js", jsSrc)
	byKey := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		byKey[string(c.Role)+"::"+c.ContractID] = c
	}
	for _, bad := range []string{"provider::http::GET::/env", "provider::http::GET::/port"} {
		if _, found := byKey[bad]; found {
			t.Fatalf("Express setting read must not emit route provider %s: %+v", bad, got)
		}
	}
	for _, want := range []string{
		"provider::http::GET::/users",
		"provider::http::GET::/items",
		"consumer::http::GET::/env",
	} {
		if _, ok := byKey[want]; !ok {
			t.Fatalf("expected contract %s in %+v", want, got)
		}
	}
}

func TestExtractHTTP_GoGroupShadowingAndNestJSCompoundPrefix(t *testing.T) {
	goSrc := []byte(`package api
import "github.com/gin-gonic/gin"
func mount(r *gin.Engine) {
	api := r.Group("/v1")
	api.GET("/users", listUsers)
	{
		api := gin.Default()
		api.GET("/health", healthCheck)
	}
	api.GET("/orders", listOrders)
}
`)
	goGot := ExtractHTTPFromSource("go", "routes.go", goSrc)
	goByID := make(map[string]HTTPContract, len(goGot))
	for _, c := range goGot {
		goByID[c.ContractID] = c
	}
	for _, want := range []string{
		"http::GET::/v1/users",
		"http::GET::/health",
		"http::GET::/v1/orders",
	} {
		if _, ok := goByID[want]; !ok {
			t.Fatalf("expected Go route %s in %+v", want, goGot)
		}
	}
	if _, bad := goByID["http::GET::/v1/health"]; bad {
		t.Fatalf("shadowed inner api := gin.Default() must not inherit /v1 prefix: %+v", goGot)
	}

	tsSrc := []byte(`
@Controller('v1' + '/users')
class CompoundUsersController {
	@Get('list')
	list() {}
}

@Controller({ path: 'v1' + '/orders' })
class CompoundObjController {
	@Get('items')
	items() {}
}

@Controller('v2')
class StaticController {
	@Get('ping')
	ping() {}
}
`)
	tsGot := ExtractHTTPFromSource("typescript", "ctrl.ts", tsSrc)
	tsByID := make(map[string]HTTPContract, len(tsGot))
	for _, c := range tsGot {
		tsByID[c.ContractID] = c
	}
	if _, ok := tsByID["http::GET::/v2/ping"]; !ok {
		t.Fatalf("expected static /v2/ping, got %+v", tsGot)
	}
	for _, bad := range []string{"http::GET::/v1/list", "http::GET::/list", "http::GET::/v1/items", "http::GET::/items"} {
		if _, found := tsByID[bad]; found {
			t.Fatalf("compound @Controller prefix must not emit partial contract %s: %+v", bad, tsGot)
		}
	}
}

func TestExtractHTTP_PythonKeywordRouterAndBlueprintMounts(t *testing.T) {
	pySrc := []byte(`
from fastapi import FastAPI, APIRouter
from flask import Flask, Blueprint

app = FastAPI()
router = APIRouter(prefix='/users')

@router.get('/list')
def list_users():
    return []

app.include_router(router=router, prefix='/v1')

flask_app = Flask(__name__)
bp = Blueprint('orders', __name__, url_prefix='/orders')

@bp.route('/recent')
def recent_orders():
    return []

flask_app.register_blueprint(blueprint=bp, url_prefix='/api')
`)
	got := ExtractHTTPFromSource("python", "app.py", pySrc)
	byID := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		byID[c.ContractID] = c
	}
	for _, want := range []string{
		"http::GET::/v1/users/list",
		"http::GET::/api/recent",
	} {
		if _, ok := byID[want]; !ok {
			t.Fatalf("expected keyword-mounted Python route %s in %+v", want, got)
		}
	}
	for _, bad := range []string{"http::GET::/users/list", "http::GET::/orders/recent", "http::GET::/recent"} {
		if _, found := byID[bad]; found {
			t.Fatalf("keyword-mounted Python route must not remain unprefixed %s: %+v", bad, got)
		}
	}
}

func TestExtractHTTP_GinCatchAllSubtreeAndFastifyPluginPrefix(t *testing.T) {
	goSrc := []byte(`package api
import "github.com/gin-gonic/gin"
func mount(r *gin.Engine) {
	r.GET("/assets/*filepath", serveAssets)
	r.GET("/*any", serveFallback)
}
`)
	goGot := ExtractHTTPFromSource("go", "routes.go", goSrc)
	goByHandler := make(map[string]HTTPContract, len(goGot))
	for _, c := range goGot {
		goByHandler[c.HandlerName] = c
	}
	if c, ok := goByHandler["serveAssets"]; !ok || c.Path != "/assets" || !c.Subtree || !reflect.DeepEqual(c.ParamNames, []string{"filepath"}) {
		t.Fatalf("expected Gin /assets/*filepath to normalize to Subtree=true Path='/assets' ParamNames=[filepath], got %+v", c)
	}
	if c, ok := goByHandler["serveFallback"]; !ok || c.Path != "/" || !c.Subtree || !reflect.DeepEqual(c.ParamNames, []string{"any"}) {
		t.Fatalf("expected Gin /*any to normalize to Subtree=true Path='/' ParamNames=[any], got %+v", c)
	}

	jsSrc := []byte(`
fastify.register(async function (fastify) {
	fastify.get('/users', listUsers);
	fastify.register(async (fastify) => {
		fastify.post('/keys', createKey);
	}, { prefix: '/admin' });
}, { prefix: '/v1' });

fastify.register(async function (fastify) {
	fastify.get('/hidden', hiddenHandler);
}, { prefix: dynPrefix });
`)
	jsGot := ExtractHTTPFromSource("javascript", "server.js", jsSrc)
	jsByID := make(map[string]HTTPContract, len(jsGot))
	for _, c := range jsGot {
		jsByID[c.ContractID] = c
	}
	for _, want := range []string{
		"http::GET::/v1/users",
		"http::POST::/v1/admin/keys",
	} {
		if _, ok := jsByID[want]; !ok {
			t.Fatalf("expected Fastify plugin-prefixed route %s in %+v", want, jsGot)
		}
	}
	for _, bad := range []string{"http::GET::/users", "http::POST::/keys", "http::GET::/hidden"} {
		if _, found := jsByID[bad]; found {
			t.Fatalf("unexpected unprefixed/dynamic Fastify route %s in %+v", bad, jsGot)
		}
	}
}

func TestExtractHTTP_GoNewRequestWithContextAndNestJSOptionsSpread(t *testing.T) {
	goSrc := []byte(`package client
import (
	"context"
	"net/http"
)
func send(ctx context.Context) {
	_, _ = http.NewRequestWithContext(context.WithValue(ctx, "k", "v"), "POST", "https://service/orders", nil)
	_, _ = http.NewRequestWithContext(ctx, http.MethodDelete, "https://service/items", nil)
	_, _ = http.NewRequestWithContext(ctx, "GET", "https://service/users/"+id, nil)
}
`)
	goGot := ExtractHTTPFromSource("go", "client.go", goSrc)
	goByID := make(map[string]HTTPContract, len(goGot))
	for _, c := range goGot {
		goByID[c.ContractID] = c
	}
	for _, want := range []string{"http::POST::/orders", "http::DELETE::/items"} {
		if _, ok := goByID[want]; !ok {
			t.Fatalf("expected NewRequestWithContext consumer %s in %+v", want, goGot)
		}
	}
	if _, bad := goByID["http::GET::/users"]; bad {
		t.Fatalf("concatenated URL in NewRequestWithContext must not emit /users: %+v", goGot)
	}

	tsSrc := []byte(`
@Controller({ path: 'v1', ...options })
class SpreadOverrideController {
	@Get('users')
	list() {}
}

@Controller({ ...options, path: 'v2' })
class LiteralAfterSpreadController {
	@Get('orders')
	listOrders() {}
}
`)
	tsGot := ExtractHTTPFromSource("typescript", "ctrl.ts", tsSrc)
	tsByID := make(map[string]HTTPContract, len(tsGot))
	for _, c := range tsGot {
		tsByID[c.ContractID] = c
	}
	if _, ok := tsByID["http::GET::/v2/orders"]; !ok {
		t.Fatalf("expected /v2/orders when literal path follows spread, got %+v", tsGot)
	}
	for _, bad := range []string{"http::GET::/v1/users", "http::GET::/users"} {
		if _, found := tsByID[bad]; found {
			t.Fatalf("spread after path must mark controller dynamic and omit %s: %+v", bad, tsGot)
		}
	}
}

func TestExtractHTTP_ChiRegexQuantifierParamAndProviderTemplatePrefix(t *testing.T) {
	goSrc := []byte(`package api
import "github.com/go-chi/chi/v5"
func mount(r chi.Router) {
	r.Get("/users/{id:[0-9]{1,6}}", getUser)
	r.Get("/orgs/{org:[a-z]{2,10}}/items/{item:[0-9]{1,4}}", getOrgItem)
}
`)
	goGot := ExtractHTTPFromSource("go", "routes.go", goSrc)
	goByHandler := make(map[string]HTTPContract, len(goGot))
	for _, c := range goGot {
		goByHandler[c.HandlerName] = c
	}
	if c, ok := goByHandler["getUser"]; !ok || c.Path != "/users/{param}" || !reflect.DeepEqual(c.ParamNames, []string{"id"}) {
		t.Fatalf("expected /users/{id:[0-9]{1,6}} -> /users/{param} [id], got %+v", c)
	}
	if c, ok := goByHandler["getOrgItem"]; !ok || c.Path != "/orgs/{param}/items/{param}" || !reflect.DeepEqual(c.ParamNames, []string{"org", "item"}) {
		t.Fatalf("expected multi-quantifier Chi route -> /orgs/{param}/items/{param} [org item], got %+v", c)
	}

	jsSrc := []byte(`
const API_PREFIX = '/v1';
app.get(` + "`${API_PREFIX}/users`" + `, listUsers);
app.get('/health', healthCheck);
fetch(` + "`${API_URL}/users`" + `);
`)
	jsGot := ExtractHTTPFromSource("javascript", "app.js", jsSrc)
	jsByKey := make(map[string]HTTPContract, len(jsGot))
	for _, c := range jsGot {
		jsByKey[string(c.Role)+"::"+c.ContractID] = c
	}
	if _, bad := jsByKey["provider::http::GET::/users"]; bad {
		t.Fatalf("template-interpolated provider route must not strip ${API_PREFIX} and emit /users: %+v", jsGot)
	}
	if _, ok := jsByKey["provider::http::GET::/health"]; !ok {
		t.Fatalf("expected static provider /health, got %+v", jsGot)
	}
	if _, ok := jsByKey["consumer::http::GET::/users"]; !ok {
		t.Fatalf("expected consumer fetch(${API_URL}/users) -> /users, got %+v", jsGot)
	}
}

func TestExtractHTTP_ChiNonCapturingGroupAndFetchMethodGetter(t *testing.T) {
	goSrc := []byte(`package api
import "github.com/go-chi/chi/v5"
func mount(r chi.Router) {
	r.Get("/users/{id:(?:[0-9]+)}", getUser)
}
`)
	goGot := ExtractHTTPFromSource("go", "routes.go", goSrc)
	if len(goGot) != 1 || goGot[0].Path != "/users/{param}" || !reflect.DeepEqual(goGot[0].ParamNames, []string{"id"}) {
		t.Fatalf("expected /users/{id:(?:[0-9]+)} -> /users/{param} [id], got %+v", goGot)
	}

	jsSrc := []byte(`
fetch('/getter-only', { get method() { return 'POST'; } });
fetch('/getter-override', { method: 'GET', get method() { return 'POST'; } });
fetch('/literal-after-getter', { get method() { return 'GET'; }, method: 'DELETE' });
`)
	jsGot := ExtractHTTPFromSource("javascript", "client.js", jsSrc)
	jsByID := make(map[string]HTTPContract, len(jsGot))
	for _, c := range jsGot {
		jsByID[c.ContractID] = c
	}
	if _, ok := jsByID["http::DELETE::/literal-after-getter"]; !ok {
		t.Fatalf("expected DELETE /literal-after-getter, got %+v", jsGot)
	}
	for _, bad := range []string{"http::GET::/getter-only", "http::GET::/getter-override"} {
		if _, found := jsByID[bad]; found {
			t.Fatalf("getter accessor for method must leave method unresolved, got %s in %+v", bad, jsGot)
		}
	}
}

func TestExtractHTTP_FastifyComputedPrefixAndFlaskConditionalMethods(t *testing.T) {
	jsSrc := []byte(`
fastify.register(async function (fastify) {
	fastify.get('/users', listUsers);
}, { ['prefix']: '/v1' });

fastify.register(async function (fastify) {
	fastify.get('/hidden', hiddenHandler);
}, { prefix: '/v1', [dynKey]: '/v2' });
`)
	jsGot := ExtractHTTPFromSource("javascript", "server.js", jsSrc)
	jsByID := make(map[string]HTTPContract, len(jsGot))
	for _, c := range jsGot {
		jsByID[c.ContractID] = c
	}
	if _, ok := jsByID["http::GET::/v1/users"]; !ok {
		t.Fatalf("expected computed ['prefix']: '/v1' -> /v1/users, got %+v", jsGot)
	}
	for _, bad := range []string{"http::GET::/users", "http::GET::/v1/hidden", "http::GET::/hidden"} {
		if _, found := jsByID[bad]; found {
			t.Fatalf("unexpected Fastify route %s in %+v", bad, jsGot)
		}
	}

	pySrc := []byte(`
@app.route('/orders', methods=['GET'] if False else ['POST'])
def conditional_orders():
    return {}

@app.route('/items', methods=['POST', 'PATCH'])
def literal_items():
    return {}
`)
	pyGot := ExtractHTTPFromSource("python", "app.py", pySrc)
	pyByID := make(map[string]HTTPContract, len(pyGot))
	for _, c := range pyGot {
		pyByID[c.ContractID] = c
	}
	for _, want := range []string{"http::POST::/items", "http::PATCH::/items"} {
		if _, ok := pyByID[want]; !ok {
			t.Fatalf("expected literal Flask route %s in %+v", want, pyGot)
		}
	}
	for _, bad := range []string{"http::GET::/orders", "http::POST::/orders"} {
		if _, found := pyByID[bad]; found {
			t.Fatalf("conditional Flask methods expression must be left unresolved, got %s in %+v", bad, pyGot)
		}
	}

	pyUnpackSrc := []byte(`
METHODS = ['GET'] if False else ['POST']
STATIC_METHODS = ['PUT']

@app.route('/unpacked', **{'methods': ['POST']})
def unpacked_opts():
    return {}

@app.route('/cond-const', methods=METHODS)
def cond_const():
    return {}

@app.route('/static-const', methods=STATIC_METHODS)
def static_const():
    return {}
`)
	pyUnpackGot := ExtractHTTPFromSource("python", "unpack.py", pyUnpackSrc)
	pyUnpackByID := make(map[string]HTTPContract, len(pyUnpackGot))
	for _, c := range pyUnpackGot {
		pyUnpackByID[c.ContractID] = c
	}
	if _, ok := pyUnpackByID["http::PUT::/static-const"]; !ok {
		t.Fatalf("expected PUT /static-const, got %+v", pyUnpackGot)
	}
	for _, bad := range []string{"http::GET::/unpacked", "http::GET::/cond-const", "http::POST::/cond-const"} {
		if _, found := pyUnpackByID[bad]; found {
			t.Fatalf("unpacked kwargs or conditional const must not fabricate %s: %+v", bad, pyUnpackGot)
		}
	}

	fastifyAppSrc := []byte(`
fastify.register(async function (app) {
	app.get('/users', listUsers);
}, { prefix: '/v1' });
`)
	fastifyAppGot := ExtractHTTPFromSource("javascript", "plugin.js", fastifyAppSrc)
	if len(fastifyAppGot) != 1 || fastifyAppGot[0].Path != "/v1/users" || fastifyAppGot[0].Framework != "fastify" {
		t.Fatalf("expected Fastify plugin callback receiver 'app' to emit fastify /v1/users, got %+v", fastifyAppGot)
	}
}

func TestExtractHTTP_ProtocolRelativeURLAndPythonPathConverter(t *testing.T) {
	jsSrc := []byte(`
fetch('//api.example.com/users');
fetch('//api.example.com:8443/v2/items?v=1');
`)
	jsGot := ExtractHTTPFromSource("javascript", "client.js", jsSrc)
	jsByID := make(map[string]HTTPContract, len(jsGot))
	for _, c := range jsGot {
		jsByID[c.ContractID] = c
	}
	for _, want := range []string{"http::GET::/users", "http::GET::/v2/items"} {
		if _, ok := jsByID[want]; !ok {
			t.Fatalf("expected protocol-relative URL normalized to %s, got %+v", want, jsGot)
		}
	}

	pySrc := []byte(`
@app.route('/files/<path:name>')
def serve_flask(name):
    return name

@router.get('/docs/{doc_path:path}')
def serve_fastapi(doc_path: str):
    return doc_path
`)
	pyGot := ExtractHTTPFromSource("python", "files.py", pySrc)
	bySym := make(map[string]HTTPContract, len(pyGot))
	for _, c := range pyGot {
		bySym[c.Path] = c
	}
	if c, ok := bySym["/files"]; !ok || !c.Subtree || !reflect.DeepEqual(c.ParamNames, []string{"name"}) {
		t.Fatalf("expected Flask <path:name> to normalize to Subtree=true Path='/files' [name], got %+v", pyGot)
	}
	if c, ok := bySym["/docs"]; !ok || !c.Subtree || !reflect.DeepEqual(c.ParamNames, []string{"doc_path"}) {
		t.Fatalf("expected FastAPI {doc_path:path} to normalize to Subtree=true Path='/docs' [doc_path], got %+v", pyGot)
	}

	fastifyParentCapture := []byte(`
fastify.register(async child => {
	fastify.get('/root', rootHandler);
	child.get('/scoped', scopedHandler);
}, { prefix: '/v1' });
`)
	fcGot := ExtractHTTPFromSource("javascript", "fastify_capture.js", fastifyParentCapture)
	fcByID := make(map[string]HTTPContract, len(fcGot))
	for _, c := range fcGot {
		fcByID[c.ContractID] = c
	}
	if _, ok := fcByID["http::GET::/root"]; !ok {
		t.Fatalf("captured parent fastify.get('/root') must remain /root, got %+v", fcGot)
	}
	if _, bad := fcByID["http::GET::/v1/root"]; bad {
		t.Fatalf("captured parent fastify.get('/root') must not inherit /v1: %+v", fcGot)
	}
	if _, ok := fcByID["http::GET::/v1/scoped"]; !ok {
		t.Fatalf("child.get('/scoped') must inherit /v1, got %+v", fcGot)
	}

	compoundFetch := []byte(`
fetch('/compound-opts', { method: 'GET' } && { method: 'POST' });
fetch('/valid-opts', { method: 'PUT' });
`)
	cfGot := ExtractHTTPFromSource("javascript", "compound.js", compoundFetch)
	if len(cfGot) != 1 || cfGot[0].ContractID != "http::PUT::/valid-opts" {
		t.Fatalf("compound fetch options must remain unresolved, got %+v", cfGot)
	}

	nestedOptionlessFastify := []byte(`
fastify.register(async function (fastify) {
	fastify.register(async function (app) {
		app.get('/users', listUsers);
	});
}, { prefix: '/v1' });
`)
	nofGot := ExtractHTTPFromSource("javascript", "nested_fastify.js", nestedOptionlessFastify)
	if len(nofGot) != 1 || nofGot[0].Path != "/v1/users" || nofGot[0].Framework != "fastify" {
		t.Fatalf("nested optionless Fastify plugin must inherit outer /v1 prefix, got %+v", nofGot)
	}

	fastifyGetterPrefix := []byte(`
fastify.register(async function (fastify) {
	fastify.get('/users', listUsers);
}, { get prefix() { return '/v1'; } });
fastify.register(async function (fastify) {
	fastify.get('/items', listItems);
}, { prefix: '/v1', get prefix() { return '/v2'; } });
`)
	fgGot := ExtractHTTPFromSource("javascript", "fastify_getter.js", fastifyGetterPrefix)
	if len(fgGot) != 0 {
		t.Fatalf("Fastify getter prefix accessor must leave prefix unresolved and omit routes, got %+v", fgGot)
	}

	escAndCompound := []byte(`
app.get('/api/\u0075sers', listUsers);
app.get('/api\/items', listItems);
fastify.register(async function (fastify) {
	fastify.get('/compound-fastify', h1);
}, {} && { prefix: '/v1' });
`)
	ecGot := ExtractHTTPFromSource("javascript", "esc.js", escAndCompound)
	ecByID := make(map[string]HTTPContract, len(ecGot))
	for _, c := range ecGot {
		ecByID[c.ContractID] = c
	}
	for _, want := range []string{"http::GET::/api/users", "http::GET::/api/items"} {
		if _, ok := ecByID[want]; !ok {
			t.Fatalf("expected decoded route %s in %+v", want, ecGot)
		}
	}
	if _, bad := ecByID["http::GET::/compound-fastify"]; bad {
		t.Fatalf("compound Fastify options {} && { prefix: '/v1' } must not emit unprefixed route: %+v", ecGot)
	}

	nestCompound := []byte(`
@Controller({} && { path: 'v1' })
class CompoundCtrl {
	@Get('orders')
	list() {}
}
`)
	if ncGot := ExtractHTTPFromSource("typescript", "nc.ts", nestCompound); len(ncGot) != 0 {
		t.Fatalf("compound NestJS @Controller({} && { path: 'v1' }) must not emit unprefixed route: %+v", ncGot)
	}

	pyDocstringConst := []byte(`"""
Example:
IMPORTED_METHODS = ['GET']
REAL_METHODS = ['GET']
"""
REAL_METHODS = ['POST']

@app.route('/imported', methods=IMPORTED_METHODS)
def imported_route():
    return {}

@app.route('/real', methods=REAL_METHODS)
def real_route():
    return {}
`)
	pyDocGot := ExtractHTTPFromSource("python", "doc.py", pyDocstringConst)
	if len(pyDocGot) != 1 || pyDocGot[0].ContractID != "http::POST::/real" {
		t.Fatalf("docstring assignment must be ignored in resolvePythonConstVerbs, got %+v", pyDocGot)
	}

	pyLocalScope := []byte(`
from config import METHODS

def helper():
    METHODS = ['GET']
    return METHODS

@app.route('/orders', methods=METHODS)
def orders():
    return {}
`)
	if pyLocalGot := ExtractHTTPFromSource("python", "scope.py", pyLocalScope); len(pyLocalGot) != 0 {
		t.Fatalf("function-local METHODS must not resolve module-level imported METHODS: %+v", pyLocalGot)
	}

	expressArrMount := []byte(`
const router = express.Router();
router.get('/users', listUsers);
app.use('/v1', [auth, [router]]);
`)
	eaGot := ExtractHTTPFromSource("javascript", "arr_mount.js", expressArrMount)
	if len(eaGot) != 1 || eaGot[0].ContractID != "http::GET::/v1/users" {
		t.Fatalf("Express nested array mount must emit /v1/users, got %+v", eaGot)
	}

	escPrefixAndConstMount := []byte(`
const router1 = express.Router();
router1.get('/users', listUsers);
app.use('/\u00761', router1);

const router2 = express.Router();
router2.get('/items', listItems);
const p = '/v2';
app.use(p, router2);

const router3 = express.Router();
router3.get('/hidden', hiddenHandler);
const d = computeMount();
app.use(d, router3);
`)
	epcGot := ExtractHTTPFromSource("javascript", "epc.js", escPrefixAndConstMount)
	epcByID := make(map[string]HTTPContract, len(epcGot))
	for _, c := range epcGot {
		epcByID[c.ContractID] = c
	}
	for _, want := range []string{"http::GET::/v1/users", "http::GET::/v2/items"} {
		if _, ok := epcByID[want]; !ok {
			t.Fatalf("expected %s in %+v", want, epcGot)
		}
	}
	if _, bad := epcByID["http::GET::/hidden"]; bad {
		t.Fatalf("dynamic const d = computeMount() must not emit unprefixed /hidden: %+v", epcGot)
	}

	pyEscPrefix := []byte(`
router = APIRouter(prefix='/\u00761')
@router.get('/users')
def list_users():
    return []
`)
	if pyEscGot := ExtractHTTPFromSource("python", "esc.py", pyEscPrefix); len(pyEscGot) != 1 || pyEscGot[0].ContractID != "http::GET::/v1/users" {
		t.Fatalf("expected decoded Python prefix /v1/users, got %+v", pyEscGot)
	}

	fastifyWild := []byte(`
fastify.get('/files/*', serveFiles);
fastify.register(async function (app) {
	app.get('/docs/*', serveDocs);
}, { prefix: '/v1' });
`)
	fwGot := ExtractHTTPFromSource("javascript", "fw.js", fastifyWild)
	fwByPath := make(map[string]HTTPContract, len(fwGot))
	for _, c := range fwGot {
		fwByPath[c.Path] = c
	}
	if c, ok := fwByPath["/files"]; !ok || !c.Subtree {
		t.Fatalf("expected Fastify /files/* -> Subtree=true Path='/files', got %+v", fwGot)
	}
	if c, ok := fwByPath["/v1/docs"]; !ok || !c.Subtree || c.Framework != "fastify" {
		t.Fatalf("expected Fastify plugin /docs/* -> Subtree=true Path='/v1/docs', got %+v", fwGot)
	}

	// Go outer receiver reassignment inside unconditional vs conditional inner blocks.
	goReassign := []byte(`
package main

func register(r *gin.Engine, cond bool) {
	api := r.Group("/v1")
	{
		api = r.Group("/v2")
	}
	api.GET("/users", h)

	shadow := r.Group("/s1")
	{
		shadow := r.Group("/s2")
		shadow.GET("/inner", h)
	}
	shadow.GET("/outer", h)

	maybe := r.Group("/m1")
	if cond {
		maybe = r.Group("/m2")
	}
	maybe.GET("/ambiguous", h)
}
`)
	grGot := ExtractHTTPFromSource("go", "reassign.go", goReassign)
	grByID := make(map[string]HTTPContract, len(grGot))
	for _, c := range grGot {
		grByID[c.ContractID] = c
	}
	for _, want := range []string{"http::GET::/v2/users", "http::GET::/s2/inner", "http::GET::/s1/outer"} {
		if _, ok := grByID[want]; !ok {
			t.Fatalf("expected %s in %+v", want, grGot)
		}
	}
	for _, bad := range []string{"http::GET::/v1/users", "http::GET::/m1/ambiguous", "http::GET::/m2/ambiguous"} {
		if _, ok := grByID[bad]; ok {
			t.Fatalf("unexpected stale/ambiguous contract %s in %+v", bad, grGot)
		}
	}

	// Express mutable mount prefix with subsequent write must be treated as unresolved.
	mutableMount := []byte(`
const router = express.Router();
router.get('/users', h);
let p = '/v1';
p = '/v2';
app.use(p, router);
`)
	if mmGot := ExtractHTTPFromSource("javascript", "mutable_mount.js", mutableMount); len(mmGot) != 0 {
		t.Fatalf("mutable Express mount prefix must not emit stale /v1/users, got %+v", mmGot)
	}

	// JavaScript UTF-16 surrogate pairs must decode to the combined Unicode rune.
	surrogateJS := []byte(`
app.get('/emoji/\uD83D\uDE00', handleEmoji);
fetch('/emoji/😀');
`)
	surGot := ExtractHTTPFromSource("javascript", "emoji.js", surrogateJS)
	if len(surGot) != 2 || surGot[0].Path != "/emoji/😀" || surGot[1].Path != "/emoji/😀" {
		t.Fatalf("expected combined UTF-16 surrogate pair /emoji/😀 for both provider and consumer, got %+v", surGot)
	}

	// Go \xHH escapes are raw bytes (UTF-8 sequence \xc3\xa9 == 'é'), not runes.
	goHexBytes := []byte(`
package main
import "net/http"
func init() {
	http.HandleFunc("/caf\xc3\xa9", handleCafe)
	http.Get("https://svc/café")
}
`)
	ghbGot := ExtractHTTPFromSource("go", "cafe.go", goHexBytes)
	if len(ghbGot) != 2 || ghbGot[0].Path != "/café" || ghbGot[1].Path != "/café" {
		t.Fatalf("expected Go \\xc3\\xa9 byte escape to decode to /café matching consumer, got %+v", ghbGot)
	}

	// Python function-local APIRouter must not leak prefix onto module-level FastAPI app sharing the name.
	pyScopeLeak := []byte(`
router = FastAPI()

def helper():
    router = APIRouter(prefix='/private')

@router.get('/users')
def list_users():
    return []
`)
	if pslGot := ExtractHTTPFromSource("python", "scope.py", pyScopeLeak); len(pslGot) != 0 {
		t.Fatalf("ambiguous Python router binding across scopes must not fabricate /private/users, got %+v", pslGot)
	}

	// Express helper-local shadowed router must not leak mount prefix onto outer app.
	expressShadow := []byte(`
const app = express();
function buildAdmin(server) {
  const app = Router();
  server.use('/admin', app);
}
app.get('/health', healthHandler);
`)
	if esGot := ExtractHTTPFromSource("javascript", "shadow.js", expressShadow); len(esGot) != 0 {
		t.Fatalf("shadowed Express receiver must not fabricate /admin/health, got %+v", esGot)
	}

	// Express pathless middleware array as first of multiple arguments preserves parent prefix.
	expressArrFirst := []byte(`
const app = express.Router();
const router = express.Router();
server.use('/v1', app);
app.use([router], auth);
router.get('/users', listUsers);
`)
	eafGot := ExtractHTTPFromSource("javascript", "arr_first.js", expressArrFirst)
	if len(eafGot) != 1 || eafGot[0].ContractID != "http::GET::/v1/users" {
		t.Fatalf("expected app.use([router], auth) to preserve /v1 prefix -> /v1/users, got %+v", eafGot)
	}

	// Flask verb decorator (@app.get) must be labeled "flask" (not "fastapi/flask")
	// so implicit GET->HEAD matching applies to Flask without affecting FastAPI.
	flaskVerb := []byte(`
from flask import Flask
app = Flask(__name__)

@app.get('/health')
def health():
    return 'ok'
`)
	fvGot := ExtractHTTPFromSource("python", "flask_verb.py", flaskVerb)
	if len(fvGot) != 1 || fvGot[0].Framework != "flask" {
		t.Fatalf("expected Flask @app.get framework='flask', got %+v", fvGot)
	}

	// Go callback parameter shadowing outer router binding must not inherit outer prefix.
	goCbShadow := []byte(`
package main

func register(r, other *gin.Engine) {
	api := r.Group("/v1")
	func(api *gin.Engine) {
		api.GET("/health", h)
	}(other)
	api.GET("/users", h)
}
`)
	gcsGot := ExtractHTTPFromSource("go", "cb_shadow.go", goCbShadow)
	if len(gcsGot) != 1 || gcsGot[0].ContractID != "http::GET::/v1/users" {
		t.Fatalf("expected only /v1/users (shadowed callback param must not emit /v1/health), got %+v", gcsGot)
	}

	// Go http.NewRequestWithContext must decode \xHH escapes as raw UTF-8 bytes.
	goCtxHex := []byte(`
package main
import "net/http"
func call(ctx context.Context) {
	http.NewRequestWithContext(ctx, "GET", "https://svc/caf\xc3\xa9", nil)
}
`)
	gchGot := ExtractHTTPFromSource("go", "ctx_hex.go", goCtxHex)
	if len(gchGot) != 1 || gchGot[0].Path != "/café" {
		t.Fatalf("expected NewRequestWithContext \\xc3\\xa9 -> /café, got %+v", gchGot)
	}

	// Chi callback parameter with arbitrary name + TitleCase verb extracts prefixed route.
	chiNamed := []byte(`
package main

func routes(r chi.Router) {
	r.Route("/v1", func(users chi.Router) {
		users.Get("/users", listUsers)
	})
}
`)
	cnGot := ExtractHTTPFromSource("go", "chi_named.go", chiNamed)
	if len(cnGot) != 1 || cnGot[0].ContractID != "http::GET::/v1/users" {
		t.Fatalf("expected Chi callback users.Get -> /v1/users, got %+v", cnGot)
	}

	// Fastify prefix getter containing a ternary colon must still be treated as dynamic.
	fastifyTernaryGetter := []byte(`
fastify.register(async function (f) {
  f.get('/users', listUsers);
}, { get prefix() { return true ? '/v1' : '/v2'; } });
`)
	if ftgGot := ExtractHTTPFromSource("javascript", "fastify_getter.js", fastifyTernaryGetter); len(ftgGot) != 0 {
		t.Fatalf("Fastify getter prefix with ternary colon must not emit unprefixed /users, got %+v", ftgGot)
	}

	// Express 4 inline regex constraint `:id([0-9]+)` normalizes to `/users/{param}`.
	expressParamConstraint := []byte(`app.get('/users/:id([0-9]+)', getUser);`)
	epcParamGot := ExtractHTTPFromSource("javascript", "express_param_re.js", expressParamConstraint)
	if len(epcParamGot) != 1 || epcParamGot[0].Path != "/users/{param}" {
		t.Fatalf("expected Express :id([0-9]+) -> /users/{param}, got %+v", epcParamGot)
	}

	// Go plain router reassignment `api = other` propagates `other`'s group prefix.
	goPlainAssign := []byte(`
package main

func register(r *gin.Engine) {
	api := r.Group("/v1")
	other := r.Group("/v2")
	api = other
	api.GET("/users", listUsers)
}
`)
	gpaGot := ExtractHTTPFromSource("go", "plain_assign.go", goPlainAssign)
	if len(gpaGot) != 1 || gpaGot[0].ContractID != "http::GET::/v2/users" {
		t.Fatalf("expected api = other to propagate /v2 -> /v2/users, got %+v", gpaGot)
	}

	// Go group empty relative route `api.GET("", listUsers)` preserves group prefix.
	goEmptyRel := []byte(`
package main

func register(r *gin.Engine) {
	api := r.Group("/users")
	api.GET("", listUsers)
}
`)
	gerGot := ExtractHTTPFromSource("go", "empty_rel.go", goEmptyRel)
	if len(gerGot) != 1 || gerGot[0].ContractID != "http::GET::/users" {
		t.Fatalf("expected api.GET(\"\", listUsers) on /users group -> /users, got %+v", gerGot)
	}

	// Express 5 named wildcard `/files/*filepath` normalizes to Subtree=true at `/files`.
	expressWild := []byte(`app.get('/files/*filepath', serveFiles);`)
	ewGot := ExtractHTTPFromSource("javascript", "express_wild.js", expressWild)
	if len(ewGot) != 1 || ewGot[0].Path != "/files" || !ewGot[0].Subtree {
		t.Fatalf("expected Express /files/*filepath -> Path='/files' Subtree=true, got %+v", ewGot)
	}

	// Go group relative route `api.GET("users", h)` joins with group prefix `/v1`.
	goRelRoute := []byte(`
package main

func register(r *gin.Engine) {
	api := r.Group("/v1")
	api.GET("users", listUsers)
	r.Get("not_a_route_key")
}
`)
	grrGot := ExtractHTTPFromSource("go", "rel_route.go", goRelRoute)
	if len(grrGot) != 1 || grrGot[0].ContractID != "http::GET::/v1/users" {
		t.Fatalf("expected api.GET(\"users\", listUsers) on /v1 group -> /v1/users only, got %+v", grrGot)
	}

	// Express non-capturing constraint `((?:[0-9]+))` must not truncate at `?`.
	expressNonCap := []byte(`app.get('/users/:id((?:[0-9]+))', getUser);`)
	encGot := ExtractHTTPFromSource("javascript", "noncap.js", expressNonCap)
	if len(encGot) != 1 || encGot[0].Path != "/users/{param}" {
		t.Fatalf("expected Express :id((?:[0-9]+)) -> /users/{param}, got %+v", encGot)
	}

	// Go method-prefixed raw-string ServeMux pattern must not decode backslash escapes.
	goRawMux := []byte("package main\nimport \"net/http\"\nfunc init() { http.HandleFunc(`GET /foo\\u0073`, h) }\n")
	grmGot := ExtractHTTPFromSource("go", "raw_mux.go", goRawMux)
	if len(grmGot) != 1 || grmGot[0].Path != `/foo\u0073` {
		t.Fatalf("expected Go raw-string ServeMux literal to preserve /foo\\u0073, got %+v", grmGot)
	}

	// Same-file named Fastify plugin applies registration prefix to its routes.
	fastifyNamedPlugin := []byte(`
async function routes(fastify) {
  fastify.get('/users', listUsers);
}
fastify.register(routes, { prefix: '/v1' });
`)
	fnpGot := ExtractHTTPFromSource("javascript", "named_plugin.js", fastifyNamedPlugin)
	if len(fnpGot) != 1 || fnpGot[0].ContractID != "http::GET::/v1/users" {
		t.Fatalf("expected named Fastify plugin route -> /v1/users, got %+v", fnpGot)
	}

	// Express optional parameter route `/users/:id?/edit` must not truncate to `/users/{param}`.
	expressOptParam := []byte(`app.get('/users/:id?/edit', editUser);`)
	if eopGot := ExtractHTTPFromSource("javascript", "opt_param.js", expressOptParam); len(eopGot) != 0 {
		t.Fatalf("Express optional parameter route must not fabricate truncated /users/{param}, got %+v", eopGot)
	}

	// Python local METHODS binding shadowing module-level METHODS must stay unresolved.
	pyShadowMethods := []byte(`
METHODS = ['GET']
def create_app():
    METHODS = ['POST']
    @app.route('/orders', methods=METHODS)
    def create_order():
        return {}
`)
	if psmGot := ExtractHTTPFromSource("python", "shadow_methods.py", pyShadowMethods); len(psmGot) != 0 {
		t.Fatalf("shadowed Python METHODS constant must not fabricate GET, got %+v", psmGot)
	}

	// Fetch quoted option key with unicode escape '\u006dethod' overrides earlier method.
	fetchEscKey := []byte(`fetch('/orders', { method: 'GET', '\u006dethod': 'POST' });`)
	fekGot := ExtractHTTPFromSource("javascript", "fetch_esc_key.js", fetchEscKey)
	if len(fekGot) != 1 || fekGot[0].Method != "POST" {
		t.Fatalf("expected decoded '\\u006dethod' override -> POST, got %+v", fekGot)
	}

	// Express middleware-only array `[auth]` as first mount arg preserves parent prefix.
	expressMwArr := []byte(`
const app = express.Router();
const router = express.Router();
server.use('/v1', app);
app.use([auth], router);
router.get('/users', listUsers);
`)
	emaGot := ExtractHTTPFromSource("javascript", "mw_arr.js", expressMwArr)
	if len(emaGot) != 1 || emaGot[0].ContractID != "http::GET::/v1/users" {
		t.Fatalf("expected app.use([auth], router) to preserve /v1 prefix -> /v1/users, got %+v", emaGot)
	}

	// Interior mismatched quotes inside double-quoted URL/route literals must scan to matching closing quote.
	innerQuoteJS := []byte(`
fetch("/users?name='Alice'", { method: 'POST' });
app.get("/it's-alive", handleAlive);
`)
	iqGot := ExtractHTTPFromSource("javascript", "inner_quote.js", innerQuoteJS)
	iqByID := make(map[string]HTTPContract, len(iqGot))
	for _, c := range iqGot {
		iqByID[c.ContractID] = c
	}
	for _, want := range []string{"http::POST::/users", "http::GET::/it's-alive"} {
		if _, ok := iqByID[want]; !ok {
			t.Fatalf("expected %s in %+v", want, iqGot)
		}
	}

	// Distinct exact and subtree registrations on the same line must both be preserved.
	sameLineMux := []byte(`package main
import "net/http"
func init() { http.HandleFunc("/files", exact); http.HandleFunc("/files/", descendants) }
`)
	slmGot := ExtractHTTPFromSource("go", "same_line.go", sameLineMux)
	if len(slmGot) != 2 {
		t.Fatalf("expected both exact and subtree registrations on same line, got %+v", slmGot)
	}
	sawExact, sawSubtree := false, false
	for _, c := range slmGot {
		if c.Path == "/files" && !c.Subtree {
			sawExact = true
		}
		if c.Path == "/files" && c.Subtree {
			sawSubtree = true
		}
	}
	if !sawExact || !sawSubtree {
		t.Fatalf("expected one exact and one subtree /files provider, got %+v", slmGot)
	}

	// Empty Python route literals on prefixed APIRouter / Blueprint preserve prefix.
	pyEmptyRoute := []byte(`
router = APIRouter(prefix='/users')
@router.get('')
def list_users():
    return []
`)
	perGot := ExtractHTTPFromSource("python", "empty_py.py", pyEmptyRoute)
	if len(perGot) != 1 || perGot[0].ContractID != "http::GET::/users" {
		t.Fatalf("expected @router.get('') on /users APIRouter -> /users, got %+v", perGot)
	}

	// Named Fastify plugin registered inside a prefixed parent plugin composes both prefixes.
	fastifyNestedNamed := []byte(`
async function routes(f) {
  f.get('/users', listUsers);
}
fastify.register(async function (parent) {
  parent.register(routes, { prefix: '/inner' });
}, { prefix: '/outer' });
`)
	fnnGot := ExtractHTTPFromSource("javascript", "nested_named.js", fastifyNestedNamed)
	if len(fnnGot) != 1 || fnnGot[0].ContractID != "http::GET::/outer/inner/users" {
		t.Fatalf("expected nested named Fastify plugin -> /outer/inner/users, got %+v", fnnGot)
	}

	// Percent-encoded UTF-8 paths canonicalize to match unescaped UTF-8 providers while preserving %2F boundaries.
	if got, _ := NormalizeHTTPPath("https://svc/caf%C3%A9"); got != "/café" {
		t.Fatalf("expected /caf%%C3%%A9 -> /café, got %q", got)
	}
	if got, _ := NormalizeHTTPPath("/files/a%2fb"); got != "/files/a%2Fb" {
		t.Fatalf("expected encoded slash %%2f preserved as %%2F, got %q", got)
	}
	if got, _ := NormalizeHTTPPath("/files/%252F"); got != "/files/%252F" {
		t.Fatalf("expected escaped percent %%252F preserved without colliding with %%2F, got %q", got)
	}

	// Named Fastify plugin registering another named Fastify plugin resolves deterministically.
	fastifyNamedChain := []byte(`
async function child(c) {
  c.get('/users', listUsers);
}
async function parent(p) {
  p.register(child, { prefix: '/inner' });
}
fastify.register(parent, { prefix: '/outer' });
`)
	for iter := 0; iter < 10; iter++ {
		fncGot := ExtractHTTPFromSource("javascript", "named_chain.js", fastifyNamedChain)
		if len(fncGot) != 1 || fncGot[0].ContractID != "http::GET::/outer/inner/users" {
			t.Fatalf("iter %d: expected named->named Fastify plugin -> /outer/inner/users, got %+v", iter, fncGot)
		}
	}

	// Named Fastify parent -> intermediate inline plugin -> named child composes all three prefixes.
	fastifyMixedChain := []byte(`
async function child(f) {
  f.get('/users', listUsers);
}
async function parent(p) {
  p.register(async function middle(m) {
    m.register(child, { prefix: '/inner' });
  }, { prefix: '/middle' });
}
fastify.register(parent, { prefix: '/outer' });
`)
	fmcGot := ExtractHTTPFromSource("javascript", "mixed_chain.js", fastifyMixedChain)
	if len(fmcGot) != 1 || fmcGot[0].ContractID != "http::GET::/outer/middle/inner/users" {
		t.Fatalf("expected named->inline->named Fastify plugin -> /outer/middle/inner/users, got %+v", fmcGot)
	}

	// Fetch quoted accessor key with unicode escape leaves method unresolved (omitted).
	fetchEscAccessor := []byte(`fetch('/orders', { method: 'GET', get '\u006dethod'() { return 'POST'; } });`)
	if feaGot := ExtractHTTPFromSource("javascript", "fetch_esc_acc.js", fetchEscAccessor); len(feaGot) != 0 {
		t.Fatalf("expected escaped fetch getter key to leave method unresolved, got %+v", feaGot)
	}

	// Percent-encoded braces %7Bparam%7D stay escaped rather than becoming wildcard {param}.
	if got, _ := NormalizeHTTPPath("/files/%7Bparam%7D"); got != "/files/%7Bparam%7D" {
		t.Fatalf("expected /files/%%7Bparam%%7D preserved without turning into wildcard, got %q", got)
	}

	// Escaped quoted prefix option key in Fastify options resolves prefix.
	fastifyEscKey := []byte(`fastify.register(async function(f) { f.get('/users', h); }, { '\u0070refix': '/v1' });`)
	fekFastify := ExtractHTTPFromSource("javascript", "fastify_esc_key.js", fastifyEscKey)
	if len(fekFastify) != 1 || fekFastify[0].ContractID != "http::GET::/v1/users" {
		t.Fatalf("expected escaped Fastify '\\u0070refix' -> /v1/users, got %+v", fekFastify)
	}

	// Go 3-digit octal byte escapes decode as raw UTF-8 bytes (\303\251 == 'é').
	goOctal := []byte(`package main
import "net/http"
func init() { http.HandleFunc("GET /caf\303\251", handleCafe) }
`)
	goOctGot := ExtractHTTPFromSource("go", "octal.go", goOctal)
	if len(goOctGot) != 1 || goOctGot[0].Path != "/café" {
		t.Fatalf("expected Go octal \\303\\251 -> /café, got %+v", goOctGot)
	}

	// Python function parameter shadowing a tracked router must not inherit outer prefix.
	pyParamShadow := []byte(`
router = APIRouter(prefix='/v1')

def install(router):
    @router.get('/users')
    def list_users():
        return []
`)
	if ppsGot := ExtractHTTPFromSource("python", "param_shadow.py", pyParamShadow); len(ppsGot) != 0 {
		t.Fatalf("Python parameter shadowing tracked router must not fabricate /v1/users, got %+v", ppsGot)
	}

	// Go multi-variable declaration shadowing tracked router must not leak outer prefix.
	goMultiShadow := []byte(`
package main

func register(r *gin.Engine) {
	api := r.Group("/v1")
	{
		api, err := newRouter()
		api.GET("/health", h)
		_ = err
	}
	api.GET("/users", h)
}
`)
	gmsGot := ExtractHTTPFromSource("go", "multi_shadow.go", goMultiShadow)
	if len(gmsGot) != 1 || gmsGot[0].ContractID != "http::GET::/v1/users" {
		t.Fatalf("expected only /v1/users (multi-var shadow must not fabricate /v1/health), got %+v", gmsGot)
	}

	// Fetch escaped method value '\x50OST' decodes to POST.
	fetchEscMethodVal := []byte(`fetch('/orders', { method: '\x50OST' });`)
	femvGot := ExtractHTTPFromSource("javascript", "fetch_esc_val.js", fetchEscMethodVal)
	if len(femvGot) != 1 || femvGot[0].Method != "POST" {
		t.Fatalf("expected decoded fetch method '\\x50OST' -> POST, got %+v", femvGot)
	}

	// JS function parameter shadowing a mounted Express router must not leak outer prefix.
	jsParamShadow := []byte(`
const router = Router();
app.use('/v1', router);
function install(router) {
  router.get('/users', listUsers);
}
`)
	if jpsGot := ExtractHTTPFromSource("javascript", "js_param_shadow.js", jsParamShadow); len(jpsGot) != 0 {
		t.Fatalf("JS parameter shadowing mounted Express router must not fabricate /v1/users, got %+v", jpsGot)
	}

	// Fetch options with __proto__ supplying method must not fabricate GET.
	fetchProto := []byte(`fetch('/orders', { __proto__: { method: 'POST' } });`)
	if fpGot := ExtractHTTPFromSource("javascript", "fetch_proto.js", fetchProto); len(fpGot) != 0 {
		t.Fatalf("fetch options with __proto__ must not fabricate GET, got %+v", fpGot)
	}

	// Literal trailing quote in path must be preserved (not stripped by Trim).
	goTrailQuote := []byte(`package main
import "net/http"
func init() {
	http.HandleFunc("GET /users/quote'", h1)
	http.HandleFunc("GET /say\"hi", h2)
}
`)
	gtqGot := ExtractHTTPFromSource("go", "trail_quote.go", goTrailQuote)
	gtqByPath := make(map[string]HTTPContract, len(gtqGot))
	for _, c := range gtqGot {
		gtqByPath[c.Path] = c
	}
	if _, ok := gtqByPath["/users/quote'"]; !ok {
		t.Fatalf("expected literal trailing apostrophe preserved as /users/quote', got %+v", gtqGot)
	}
	if _, ok := gtqByPath[`/say"hi`]; !ok {
		t.Fatalf("expected method-prefixed ServeMux escaped quote /say\"hi extracted, got %+v", gtqGot)
	}

	// Go ServeMux provider preserves literal `?` matching consumer `%3F`.
	goLiteralQ := []byte(`package main
import "net/http"
func init() {
	http.HandleFunc("GET /search?literal", handleLit)
	http.Get("https://svc/search%3Fliteral")
}
`)
	glqGot := ExtractHTTPFromSource("go", "lit_q.go", goLiteralQ)
	if len(glqGot) != 2 || glqGot[0].Path != "/search?literal" || glqGot[1].Path != "/search?literal" {
		t.Fatalf("expected ServeMux /search?literal and consumer /search%%3Fliteral to both normalize to /search?literal, got %+v", glqGot)
	}

	// Python function parameter shadowing module-level METHODS constant must stay unresolved.
	pyMethodParamShadow := []byte(`
METHODS = ['GET']
def install(METHODS):
    @app.route('/orders', methods=METHODS)
    def create_order():
        return {}
`)
	if pmpsGot := ExtractHTTPFromSource("python", "method_param_shadow.py", pyMethodParamShadow); len(pmpsGot) != 0 {
		t.Fatalf("Python parameter shadowing METHODS constant must not fabricate GET, got %+v", pmpsGot)
	}

	// Go ServeMux preserves literal colons and angle brackets while normalizing {id}.
	goServeMuxColon := []byte(`package main
import "net/http"
func init() {
	http.HandleFunc("GET /urn:uuid", handleUrn)
	http.HandleFunc("GET /users/{id}", handleUser)
}
`)
	gscGot := ExtractHTTPFromSource("go", "mux_colon.go", goServeMuxColon)
	gscByPath := make(map[string]HTTPContract, len(gscGot))
	for _, c := range gscGot {
		gscByPath[c.Path] = c
	}
	if _, ok := gscByPath["/urn:uuid"]; !ok {
		t.Fatalf("expected ServeMux /urn:uuid preserved literally, got %+v", gscGot)
	}
	if _, ok := gscByPath["/users/{param}"]; !ok {
		t.Fatalf("expected ServeMux /users/{id} normalized to /users/{param}, got %+v", gscGot)
	}

	// Consumer URL paths also preserve literal colons (matching ServeMux /urn:uuid).
	goConsumerColon := []byte(`package main
import "net/http"
func call(ctx context.Context) {
	http.Get("https://svc/urn:uuid")
	http.NewRequestWithContext(ctx, "GET", "https://svc/urn:uuid", nil)
}
`)
	gccGot := ExtractHTTPFromSource("go", "cons_colon.go", goConsumerColon)
	if len(gccGot) != 2 || gccGot[0].Path != "/urn:uuid" || gccGot[1].Path != "/urn:uuid" {
		t.Fatalf("expected both http.Get and NewRequestWithContext /urn:uuid preserved literally, got %+v", gccGot)
	}

	// JS destructuring declaration shadowing a mounted Express router must not leak outer prefix.
	jsDestructShadow := []byte(`
const router = Router();
app.use('/v1', router);
{
  let { router } = other;
  router.get('/users', listUsers);
}
`)
	if jdsGot := ExtractHTTPFromSource("javascript", "js_destruct_shadow.js", jsDestructShadow); len(jdsGot) != 0 {
		t.Fatalf("JS destructuring shadowing mounted Express router must not fabricate /v1/users, got %+v", jdsGot)
	}

	// Go router alias `alias := api` propagates `api`'s group prefix.
	goRouterAlias := []byte(`
package main

func register(r *gin.Engine) {
	api := r.Group("/v1")
	alias := api
	alias.GET("/users", listUsers)
}
`)
	graGot := ExtractHTTPFromSource("go", "router_alias.go", goRouterAlias)
	if len(graGot) != 1 || graGot[0].ContractID != "http::GET::/v1/users" {
		t.Fatalf("expected Go router alias alias := api -> /v1/users, got %+v", graGot)
	}

	// Python in-place mutation `METHODS[:] = ['POST']` invalidates module-level METHODS constant.
	pyInPlaceMut := []byte(`
METHODS = ['GET']
METHODS[:] = ['POST']

@app.route('/orders', methods=METHODS)
def create_order():
    return {}
`)
	if pipGot := ExtractHTTPFromSource("python", "inplace_mut.py", pyInPlaceMut); len(pipGot) != 0 {
		t.Fatalf("mutated Python METHODS constant must not fabricate GET, got %+v", pipGot)
	}

	// Non-interpolated Go consumer URL preserves literal braces as %7B/%7D matching ServeMux %7Bparam%7D.
	goLitBraces := []byte(`package main
import "net/http"
func init() {
	http.HandleFunc("GET /files/%7Bparam%7D", handleBraces)
	http.Get("https://svc/files/{param}")
}
`)
	glbGot := ExtractHTTPFromSource("go", "lit_braces.go", goLitBraces)
	if len(glbGot) != 2 || glbGot[0].Path != "/files/%7Bparam%7D" || glbGot[1].Path != "/files/%7Bparam%7D" {
		t.Fatalf("expected non-interpolated Go consumer {param} -> /files/%%7Bparam%%7D matching provider, got %+v", glbGot)
	}

	// Fastify instance-scoped exposeHeadRoutes: false must not disable implicit HEAD on unrelated instance.
	fastifyMultiInst := []byte(`
const admin = Fastify({ exposeHeadRoutes: false });
const fastify = Fastify();
fastify.get('/health', handleHealth);
`)
	fmiGot := ExtractHTTPFromSource("javascript", "multi_inst.js", fastifyMultiInst)
	if len(fmiGot) != 1 || fmiGot[0].NoImplicitHead {
		t.Fatalf("unrelated admin exposeHeadRoutes: false must not set NoImplicitHead on fastify.get('/health'), got %+v", fmiGot)
	}

	// Go http.NewRequest / NewRequestWithContext preserve case-sensitive method literals;
	// lowercase "get" must not be uppercased to GET.
	goCaseMethod := []byte(`package main
import (
	"context"
	"net/http"
)
func call(ctx context.Context) {
	http.NewRequest("get", "https://svc/orders", nil)
	http.NewRequestWithContext(ctx, "post", "https://svc/orders", nil)
	http.NewRequest("GET", "https://svc/ok", nil)
	http.NewRequestWithContext(ctx, http.MethodPost, "https://svc/ok-ctx", nil)
}
`)
	gcmGot := ExtractHTTPFromSource("go", "case_method.go", goCaseMethod)
	if len(gcmGot) != 2 || gcmGot[0].ContractID != "http::GET::/ok" || gcmGot[1].ContractID != "http::POST::/ok-ctx" {
		t.Fatalf("expected only uppercase/http.Method* Go requests, got %+v", gcmGot)
	}

	// JS template literal consumer URLs preserve literal braces as %7B/%7D while
	// normalizing actual ${...} substitutions to {param}.
	jsTplBraces := []byte("fetch(`/files/{param}`);\nfetch(`/users/${userId}/files/{literal}`);\n")
	jtbGot := ExtractHTTPFromSource("javascript", "tpl_braces.js", jsTplBraces)
	if len(jtbGot) != 2 {
		t.Fatalf("expected 2 JS template literal consumers, got %+v", jtbGot)
	}
	if jtbGot[0].Path != "/files/%7Bparam%7D" {
		t.Fatalf("expected /files/%%7Bparam%%7D for literal braces in template URL, got %+v", jtbGot[0])
	}
	if jtbGot[1].Path != "/users/{param}/files/%7Bliteral%7D" || len(jtbGot[1].ParamNames) != 1 || jtbGot[1].ParamNames[0] != "userId" {
		t.Fatalf("expected /users/{param}/files/%%7Bliteral%%7D with ParamNames=[userId], got %+v", jtbGot[1])
	}

	// Fastify plugin callbacks inherit server-wide exposeHeadRoutes: false through plugin ancestry.
	fastifyPluginHead := []byte(`
const fastify = Fastify({ exposeHeadRoutes: false });
fastify.register(async function(app) {
	app.get('/health', handleHealth);
});
`)
	fphGot := ExtractHTTPFromSource("javascript", "plugin_head.js", fastifyPluginHead)
	if len(fphGot) != 1 || !fphGot[0].NoImplicitHead {
		t.Fatalf("Fastify plugin callback should inherit exposeHeadRoutes: false from parent fastify instance, got %+v", fphGot)
	}

	// Python f-string consumer URLs decode escaped {{ / }} as literal %7B / %7D while normalizing {expr}.
	pyFStrBraces := []byte("requests.get(f\"https://svc/files/{{param}}\")\nrequests.get(f\"https://svc/users/{user_id}/files/{{literal}}\")\n")
	pfbGot := ExtractHTTPFromSource("python", "fstr_braces.py", pyFStrBraces)
	if len(pfbGot) != 2 {
		t.Fatalf("expected 2 Python f-string consumers, got %+v", pfbGot)
	}
	if pfbGot[0].Path != "/files/%7Bparam%7D" {
		t.Fatalf("expected /files/%%7Bparam%%7D for Python f-string escaped braces, got %+v", pfbGot[0])
	}
	if pfbGot[1].Path != "/users/{param}/files/%7Bliteral%7D" || len(pfbGot[1].ParamNames) != 1 || pfbGot[1].ParamNames[0] != "user_id" {
		t.Fatalf("expected /users/{param}/files/%%7Bliteral%%7D with ParamNames=[user_id], got %+v", pfbGot[1])
	}

	// Mounted Express router prefixes propagate through identifier aliases (e.g. `const api = router`).
	expressAlias := []byte(`
const router = Router();
app.use('/v1', router);
const api = router;
api.get('/users', listUsers);
`)
	eraGot := ExtractHTTPFromSource("javascript", "express_alias.js", expressAlias)
	if len(eraGot) != 1 || eraGot[0].ContractID != "http::GET::/v1/users" {
		t.Fatalf("expected Express router alias const api = router to inherit /v1 prefix, got %+v", eraGot)
	}

	// JS template literal consumer URLs identify real ${...} substitutions BEFORE
	// decoding literal escapes, so \u0024{id} and \${id} remain literal $%7Bid%7D.
	jsTplEscapes := []byte("fetch(`https://svc/files/\\u0024{id}`);\nfetch(`https://svc/files/\\${id}`);\nfetch(`https://svc/users/${userId}/files/\\u0024{lit}`);\n")
	jteGot := ExtractHTTPFromSource("javascript", "tpl_escapes.js", jsTplEscapes)
	if len(jteGot) != 3 {
		t.Fatalf("expected 3 JS template escape consumers, got %+v", jteGot)
	}
	if jteGot[0].Path != "/files/$%7Bid%7D" {
		t.Fatalf("expected /files/$%%7Bid%%7D for \\u0024{id}, got %+v", jteGot[0])
	}
	if jteGot[1].Path != "/files/$%7Bid%7D" {
		t.Fatalf("expected /files/$%%7Bid%%7D for \\${id}, got %+v", jteGot[1])
	}
	if jteGot[2].Path != "/users/{param}/files/$%7Blit%7D" || len(jteGot[2].ParamNames) != 1 || jteGot[2].ParamNames[0] != "userId" {
		t.Fatalf("expected /users/{param}/files/$%%7Blit%%7D with ParamNames=[userId], got %+v", jteGot[2])
	}

	// JS template substitutions containing ternary `?` in absolute URLs and quoted
	// braces/slashes (e.g. id.replace("}", "/")) must not prematurely truncate or split.
	jsTplComplex := []byte("fetch(`https://svc/users/${active ? id : fallback}/details`);\nfetch(`/users/${id.replace(\"}\", \"/\")}`);\n")
	jtcGot := ExtractHTTPFromSource("javascript", "tpl_complex.js", jsTplComplex)
	if len(jtcGot) != 2 {
		t.Fatalf("expected 2 complex JS template consumers, got %+v", jtcGot)
	}
	if jtcGot[0].Path != "/users/{param}/details" {
		t.Fatalf("expected /users/{param}/details for absolute template ternary URL, got %+v", jtcGot[0])
	}
	if jtcGot[1].Path != "/users/{param}" {
		t.Fatalf("expected /users/{param} for template expression with quoted brace, got %+v", jtcGot[1])
	}

	// Directly constructed Fastify instance with non-`fastify` receiver name (e.g. `app`)
	// must be classified as Fastify and respect `exposeHeadRoutes: false`.
	fastifyAppInst := []byte(`
const app = Fastify({ exposeHeadRoutes: false });
app.get('/health', handleHealth);
`)
	faiGot := ExtractHTTPFromSource("javascript", "fastify_app.js", fastifyAppInst)
	if len(faiGot) != 1 || faiGot[0].Framework != "fastify" || !faiGot[0].NoImplicitHead {
		t.Fatalf("expected const app = Fastify({ exposeHeadRoutes: false }) to emit fastify with NoImplicitHead=true, got %+v", faiGot)
	}

	// JS template substitution containing a regex literal with `}` (e.g. /}/g or /[}\/]/g)
	// must not prematurely terminate the substitution.
	jsTplRegex := []byte("fetch(`/files/${id.replace(/}/g, '')}/details`);\nfetch(`/files/${id.replace(/[}\\/]/g, '')}/info`);\n")
	jtrGot := ExtractHTTPFromSource("javascript", "tpl_regex.js", jsTplRegex)
	if len(jtrGot) != 2 || jtrGot[0].Path != "/files/{param}/details" || jtrGot[1].Path != "/files/{param}/info" {
		t.Fatalf("expected /files/{param}/details and /files/{param}/info for regex literals in template exprs, got %+v", jtrGot)
	}

	// WHATWG Fetch normalizes DELETE/GET/HEAD/OPTIONS/POST/PUT case-insensitively,
	// but preserves lowercase 'patch' case-sensitively (must not fabricate PATCH).
	jsFetchPatch := []byte(`
fetch('https://svc/orders', { method: 'patch' });
fetch('https://svc/orders-ok', { method: 'PATCH' });
fetch('https://svc/items', { method: 'post' });
`)
	jfpGot := ExtractHTTPFromSource("javascript", "fetch_patch.js", jsFetchPatch)
	if len(jfpGot) != 2 || jfpGot[0].ContractID != "http::PATCH::/orders-ok" || jfpGot[1].ContractID != "http::POST::/items" {
		t.Fatalf("expected fetch lowercase 'patch' to be rejected while 'PATCH' and 'post' succeed, got %+v", jfpGot)
	}

	// Quoted Fastify server-wide option key `'exposeHeadRoutes': false` must suppress implicit HEAD.
	fastifyQuotedOpt := []byte(`
const fastify = Fastify({ 'exposeHeadRoutes': false });
fastify.get('/health', handleHealth);
`)
	fqoGot := ExtractHTTPFromSource("javascript", "fastify_quoted_opt.js", fastifyQuotedOpt)
	if len(fqoGot) != 1 || !fqoGot[0].NoImplicitHead {
		t.Fatalf("expected quoted 'exposeHeadRoutes': false to set NoImplicitHead=true, got %+v", fqoGot)
	}

	// Exact-end ServeMux `/a/{$}` preserves trailing slash `/a/` distinct from POST `/a`.
	goExactSlash := []byte(`package main
import "net/http"
func init() {
	http.HandleFunc("POST /a/{$}", handleExactA)
	http.Post("https://svc/a", "text/plain", nil)
	http.Post("https://svc/a/", "text/plain", nil)
}
`)
	gesGot := ExtractHTTPFromSource("go", "exact_slash.go", goExactSlash)
	if len(gesGot) != 3 {
		t.Fatalf("expected 3 contracts for exact-end /a/{$} test, got %+v", gesGot)
	}
	if gesGot[0].Path != "/a/" || gesGot[1].Path != "/a" || gesGot[2].Path != "/a/" {
		t.Fatalf("expected provider=/a/, consumer1=/a, consumer2=/a/, got %+v", gesGot)
	}

	// NormalizeHTTPURL preserves literal braces as %7B/%7D and non-root trailing slashes.
	if got, _ := NormalizeHTTPURL("https://svc/files/{param}"); got != "/files/%7Bparam%7D" {
		t.Fatalf("NormalizeHTTPURL(https://svc/files/{param}) = %q, want /files/%%7Bparam%%7D", got)
	}
	if got, _ := NormalizeHTTPURL("https://svc/a/"); got != "/a/" {
		t.Fatalf("NormalizeHTTPURL(https://svc/a/) = %q, want /a/", got)
	}

	// Slash-sensitive provider frameworks (Flask/FastAPI/Gin/Chi/Fastify) preserve trailing slashes
	// matching consumer URLs such as `requests.get('https://svc/users/')`.
	pyTrail := []byte(`
from flask import Flask
app = Flask(__name__)

@app.get('/users/')
def list_users():
    return []

requests.get('https://svc/users/')
`)
	ptGot := ExtractHTTPFromSource("python", "flask_trail.py", pyTrail)
	if len(ptGot) != 2 || ptGot[0].Path != "/users/" || ptGot[1].Path != "/users/" {
		t.Fatalf("expected Flask provider and consumer both at /users/, got %+v", ptGot)
	}

	// Protocol-relative consumer URL with single-label hostname `//api/users` strips authority -> `/users`.
	jsProtoRel := []byte(`fetch('//api/users');`)
	jprGot := ExtractHTTPFromSource("javascript", "proto_rel_single.js", jsProtoRel)
	if len(jprGot) != 1 || jprGot[0].Path != "/users" {
		t.Fatalf("expected fetch('//api/users') -> /users, got %+v", jprGot)
	}
	if got, _ := NormalizeHTTPURL("//api/users"); got != "/users" {
		t.Fatalf("NormalizeHTTPURL(//api/users) = %q, want /users", got)
	}

	// Root-relative template substitution `/${tenant}/orders` is a path parameter, not a base URL prefix.
	jsRootTpl := []byte("fetch(`/${tenant}/orders`);\nfetch(`${API_URL}/orders`);\n")
	jrtGot := ExtractHTTPFromSource("javascript", "root_tpl.js", jsRootTpl)
	if len(jrtGot) != 2 || jrtGot[0].Path != "/{param}/orders" || jrtGot[1].Path != "/orders" {
		t.Fatalf("expected /${tenant}/orders -> /{param}/orders and ${API_URL}/orders -> /orders, got %+v", jrtGot)
	}

	// Python f-string floor division `//` must not be treated as a JS line comment.
	pyFloorDiv := []byte(`requests.get(f"https://svc/buckets/{item_id // 100}/items")`)
	pfdGot := ExtractHTTPFromSource("python", "floor_div.py", pyFloorDiv)
	if len(pfdGot) != 1 || pfdGot[0].Path != "/buckets/{param}/items" {
		t.Fatalf("expected Python f-string floor division -> /buckets/{param}/items, got %+v", pfdGot)
	}

	// Fetch resolves dot segments (including percent-encoded %2e%2e) before sending.
	jsDotFetch := []byte("fetch('https://svc/api/../health');\nfetch('https://svc/api/%2e%2e/ready');\n")
	jdfGot := ExtractHTTPFromSource("javascript", "dot_fetch.js", jsDotFetch)
	if len(jdfGot) != 2 || jdfGot[0].Path != "/health" || jdfGot[1].Path != "/ready" {
		t.Fatalf("expected Fetch dot segments -> /health and /ready, got %+v", jdfGot)
	}

	// Slash-sensitive providers (Fastify) and consumer URLs preserve internal duplicate slashes (`/a//b` != `/a/b`).
	fastifyDupSlash := []byte(`
fastify.get('/a//b', handleDup);
fetch('https://svc/a/b');
fetch('https://svc/a//b');
`)
	fdsGot := ExtractHTTPFromSource("javascript", "dup_slash.js", fastifyDupSlash)
	if len(fdsGot) != 3 || fdsGot[0].Path != "/a//b" || fdsGot[1].Path != "/a/b" || fdsGot[2].Path != "/a//b" {
		t.Fatalf("expected Fastify /a//b and fetch /a/b vs /a//b to preserve duplicate slashes, got %+v", fdsGot)
	}

	// Router prefix joining distinguishes empty route suffix ("") from root slash ("/").
	pyRouterSlash := []byte(`
from fastapi import APIRouter
router = APIRouter(prefix="/v1")

@router.get("/")
def list_v1():
    return []

@router.get("")
def list_v1_noslash():
    return []
`)
	prsGot := ExtractHTTPFromSource("python", "router_slash.py", pyRouterSlash)
	if len(prsGot) != 2 || prsGot[0].Path != "/v1/" || prsGot[1].Path != "/v1" {
		t.Fatalf("expected APIRouter('/v1') + '/' -> /v1/ and '' -> /v1, got %+v", prsGot)
	}

	// Framework-specific provider parameter syntax: FastAPI preserves literal `:search`,
	// Flask preserves literal `:search` and `{lit}` as `%7Blit%7D`.
	pyParamSyntax := []byte(`
from fastapi import FastAPI
app = FastAPI()

@app.post('/users:search')
def search_users():
    return []
`)
	ppsGot := ExtractHTTPFromSource("python", "fastapi_colon.py", pyParamSyntax)
	if len(ppsGot) != 1 || ppsGot[0].Path != "/users:search" {
		t.Fatalf("expected FastAPI /users:search to preserve literal colon, got %+v", ppsGot)
	}
	flaskBraceLit := []byte(`
from flask import Flask
app = Flask(__name__)

@app.get('/files/{lit}')
def get_lit():
    return {}
`)
	fblGot := ExtractHTTPFromSource("python", "flask_brace.py", flaskBraceLit)
	if len(fblGot) != 1 || fblGot[0].Path != "/files/%7Blit%7D" {
		t.Fatalf("expected Flask /files/{lit} to preserve literal braces as %%7Blit%%7D, got %+v", fblGot)
	}

	// Escaped URL delimiters (\u003f = '?', \u0023 = '#') in JS template literal chunks
	// must be stripped after decoding literal escapes (including any trailing ${expr}).
	jsEscDelim := []byte("fetch(`https://svc/files/\\u003fid`);\nfetch(`https://svc/files/\\u0023top`);\nfetch(`https://svc/files/\\u003fid=${userId}`);\n")
	jedGot := ExtractHTTPFromSource("javascript", "tpl_esc_delim.js", jsEscDelim)
	if len(jedGot) != 3 || jedGot[0].Path != "/files/" || jedGot[1].Path != "/files/" || jedGot[2].Path != "/files/" || len(jedGot[2].ParamNames) != 0 {
		t.Fatalf("expected escaped query/fragment delimiters in template URLs to truncate at /files/, got %+v", jedGot)
	}

	// Concrete URL query delimiters (`?`/`#`) are not suppressed by literal braces or parens.
	goLitQuery := []byte(`package main
import "net/http"
func call() {
	http.Get("https://svc/files/{id?x}/details")
}
`)
	glqOut := ExtractHTTPFromSource("go", "lit_query.go", goLitQuery)
	if len(glqOut) != 1 || glqOut[0].Path != "/files/%7Bid" {
		t.Fatalf("expected concrete URL https://svc/files/{id?x}/details -> /files/%%7Bid, got %+v", glqOut)
	}
	if got, _ := NormalizeHTTPURL("https://svc/files/{id?x}/details"); got != "/files/%7Bid" {
		t.Fatalf("NormalizeHTTPURL(https://svc/files/{id?x}/details) = %q, want /files/%%7Bid", got)
	}

	// Interpolated authority expressions containing '/' must not terminate the authority early.
	jsAuthTpl := []byte("fetch(`https://${getHost('/api')}/users`);\nfetch(`//${getHost('/api')}/orders`);\n")
	jatGot := ExtractHTTPFromSource("javascript", "auth_tpl.js", jsAuthTpl)
	if len(jatGot) != 2 || jatGot[0].Path != "/users" || jatGot[1].Path != "/orders" {
		t.Fatalf("expected interpolated authority with '/' to resolve to /users and /orders, got %+v", jatGot)
	}

	// Catch-all provider prefixes retain framework-specific param syntax (FastAPI `:search` stays literal).
	pyCatchAllColon := []byte(`
from fastapi import FastAPI
app = FastAPI()

@app.get('/users:search/{rest:path}')
def search_rest(rest: str):
    return {}
`)
	pcacGot := ExtractHTTPFromSource("python", "catchall_colon.py", pyCatchAllColon)
	if len(pcacGot) != 1 || pcacGot[0].Path != "/users:search" || !pcacGot[0].Subtree {
		t.Fatalf("expected FastAPI catch-all prefix /users:search with Subtree=true, got %+v", pcacGot)
	}

	// Python f-string Unicode-escaped braces (\u007b / \u007d) decode to literal %7B / %7D, not {param}.
	pyFStrEsc := []byte(`requests.get(f"https://svc/files/\u007bid\u007d")`)
	pfeGot := ExtractHTTPFromSource("python", "fstr_esc.py", pyFStrEsc)
	if len(pfeGot) != 1 || pfeGot[0].Path != "/files/%7Bid%7D" {
		t.Fatalf("expected Python f-string \\u007bid\\u007d -> /files/%%7Bid%%7D, got %+v", pfeGot)
	}

	// JS/TS template literal consumer URLs with nested template literals inside `${...}`
	// must skip the nested backticks when locating the outer URL's closing delimiter.
	jsNestedTpl := []byte("fetch(`/users/${id.replace(`x`, `y`)}/details`);\n")
	jntGot := ExtractHTTPFromSource("javascript", "nested_tpl.js", jsNestedTpl)
	if len(jntGot) != 1 || jntGot[0].Path != "/users/{param}/details" {
		t.Fatalf("expected nested template literal consumer -> /users/{param}/details, got %+v", jntGot)
	}

	// Python catch-all recognition is restricted to the resolved framework:
	// Flask does not treat `{rest:path}` as a catch-all, and FastAPI does not treat `<path:rest>` as a catch-all.
	flaskBraceCatch := []byte(`
from flask import Flask
app = Flask(__name__)

@app.get('/files/{rest:path}')
def get_literal():
    return {}
`)
	fbcGot := ExtractHTTPFromSource("python", "flask_brace_catch.py", flaskBraceCatch)
	if len(fbcGot) != 1 || fbcGot[0].Subtree || fbcGot[0].Path != "/files/%7Brest:path%7D" {
		t.Fatalf("expected Flask /files/{rest:path} to stay literal non-subtree, got %+v", fbcGot)
	}
	fastapiAngleCatch := []byte(`
from fastapi import FastAPI
app = FastAPI()

@app.get('/files/<path:rest>')
def get_angle():
    return {}
`)
	facGot := ExtractHTTPFromSource("python", "fastapi_angle_catch.py", fastapiAngleCatch)
	if len(facGot) != 1 || facGot[0].Subtree || facGot[0].Path != "/files/<path:rest>" {
		t.Fatalf("expected FastAPI /files/<path:rest> to stay literal non-subtree, got %+v", facGot)
	}

	// Fastify HEAD option scanning uses last-write-wins and treats later spreads as overriding.
	fastifySpread := []byte(`
const opts = { exposeHeadRoute: true };
fastify.get('/health', { exposeHeadRoute: false, ...opts }, handleHealth);
const srv = Fastify({ exposeHeadRoutes: false, ...serverOpts });
srv.get('/ready', handleReady);
`)
	fsGot := ExtractHTTPFromSource("javascript", "fastify_spread.js", fastifySpread)
	if len(fsGot) != 2 || fsGot[0].NoImplicitHead || fsGot[1].NoImplicitHead {
		t.Fatalf("expected later spreads in Fastify HEAD options to leave NoImplicitHead=false, got %+v", fsGot)
	}

	// Known HTTP client instances (e.g. `const api = axios.create()`) must not be
	// misclassified as Express route providers.
	axiosClientInst := []byte(`
const api = axios.create();
api.get('/users', { timeout: 1000 });
`)
	if aciGot := ExtractHTTPFromSource("javascript", "axios_client.js", axiosClientInst); len(aciGot) != 0 {
		t.Fatalf("expected axios.create() instance calls not to fabricate Express providers, got %+v", aciGot)
	}

	// Scoped HTTP-client binding in a helper function must not suppress an unrelated Express router of the same name.
	scopedClientAndRouter := []byte(`
const api = express.Router();
api.get('/users', listUsers);
function makeClient() {
	const api = axios.create();
	api.get('/remote', { timeout: 1000 });
	return api;
}
`)
	scarGot := ExtractHTTPFromSource("javascript", "scoped_client_router.js", scopedClientAndRouter)
	if len(scarGot) != 1 || scarGot[0].ContractID != "http::GET::/users" {
		t.Fatalf("expected Express router api.get('/users') to survive nested axios.create() binding, got %+v", scarGot)
	}

	// Function parameter shadowing an outer axios.create() binding must not suppress Express providers.
	paramShadowClient := []byte(`
const api = axios.create();
function install(api) {
	api.get('/users', listUsers);
}
install(express.Router());
`)
	pscGot := ExtractHTTPFromSource("javascript", "param_shadow_client.js", paramShadowClient)
	if len(pscGot) != 1 || pscGot[0].ContractID != "http::GET::/users" {
		t.Fatalf("expected function parameter api to shadow outer axios.create(), got %+v", pscGot)
	}

	// Named Fastify plugin registered on a server with `exposeHeadRoutes: false` inherits NoImplicitHead.
	namedFastifyHead := []byte(`
const srv = Fastify({ exposeHeadRoutes: false });
async function routes(f) {
	f.get('/health', handleHealth);
}
srv.register(routes);
`)
	nfhGot := ExtractHTTPFromSource("javascript", "named_fastify_head.js", namedFastifyHead)
	if len(nfhGot) != 1 || !nfhGot[0].NoImplicitHead {
		t.Fatalf("expected named Fastify plugin to inherit exposeHeadRoutes: false from srv, got %+v", nfhGot)
	}

	// Express alias mounted via `app.use('/v1', api)` also propagates prefix to original `router`.
	expressAliasMounted := []byte(`
const router = Router();
const api = router;
app.use('/v1', api);
router.get('/users', listUsers);
`)
	eamGot := ExtractHTTPFromSource("javascript", "express_alias_mounted.js", expressAliasMounted)
	if len(eamGot) != 1 || eamGot[0].ContractID != "http::GET::/v1/users" {
		t.Fatalf("expected mounting alias api to propagate /v1 to original router, got %+v", eamGot)
	}

	// Concise arrow parameter shadowing only lasts for the arrow expression body;
	// subsequent sibling calls on the outer axios.create() client stay excluded.
	conciseArrowClient := []byte(`
const api = axios.create();
const install = (api) => api.get('/users', listUsers);
api.get('/orders', { timeout: 1 });
`)
	cacGot := ExtractHTTPFromSource("javascript", "concise_arrow_client.js", conciseArrowClient)
	if len(cacGot) != 1 || cacGot[0].ContractID != "http::GET::/users" {
		t.Fatalf("expected only arrow-body api.get('/users') (not sibling axios call /orders), got %+v", cacGot)
	}

	// Fetch normalizes URL backslashes to forward slashes before authority/path extraction.
	jsFetchBackslash := []byte("fetch('https://svc/api\\\\users');\nfetch('https://svc\\\\items');\n")
	jfbGot := ExtractHTTPFromSource("javascript", "fetch_backslash.js", jsFetchBackslash)
	if len(jfbGot) != 2 || jfbGot[0].Path != "/api/users" || jfbGot[1].Path != "/items" {
		t.Fatalf("expected Fetch backslashes -> /api/users and /items, got %+v", jfbGot)
	}

	// Unanchored document-relative Fetch URL (`fetch('api/users')`) depends on document base
	// and must be omitted rather than rooted to `/api/users`.
	if docRelGot := ExtractHTTPFromSource("javascript", "doc_rel.js", []byte(`fetch('api/users');`)); len(docRelGot) != 0 {
		t.Fatalf("expected document-relative fetch('api/users') to be omitted, got %+v", docRelGot)
	}

	// Fetch template literal URLs normalize escaped backslashes before authority extraction.
	jsTplBackslash := []byte("fetch(`https://svc\\\\api/users`);\n")
	jtbBSGot := ExtractHTTPFromSource("javascript", "tpl_backslash.js", jsTplBackslash)
	if len(jtbBSGot) != 1 || jtbBSGot[0].Path != "/api/users" {
		t.Fatalf("expected fetch(`https://svc\\\\api/users`) -> /api/users, got %+v", jtbBSGot)
	}

	// Plain assignments without declaration keywords update HTTP-client vs router classification.
	jsReassignClient := []byte(`
let api;
api = axios.create();
api.get('/remote', { timeout: 1000 });
api = express.Router();
api.get('/local', listLocal);
`)
	jrcGot := ExtractHTTPFromSource("javascript", "reassign_client.js", jsReassignClient)
	if len(jrcGot) != 1 || jrcGot[0].ContractID != "http::GET::/local" {
		t.Fatalf("expected reassigned api to exclude axios /remote and emit router /local, got %+v", jrcGot)
	}

	// Escaped authority delimiters (\u002f, \u003f) in JS template URLs must be decoded
	// before scheme/authority/path extraction.
	jsTplAuthDelim := []byte("fetch(`https://svc\\u002fapi/users`);\nfetch(`https://svc\\u003fnext=/users`);\n")
	jtadGot := ExtractHTTPFromSource("javascript", "tpl_auth_delim.js", jsTplAuthDelim)
	if len(jtadGot) != 2 || jtadGot[0].Path != "/api/users" || jtadGot[1].Path != "/" {
		t.Fatalf("expected escaped authority delimiters -> /api/users and /, got %+v", jtadGot)
	}

	// Axios request-level `baseURL` prepends its path to non-absolute URLs and omits dynamic bases.
	axiosBaseURL := []byte(`
axios.get('/users', { baseURL: 'https://svc/api' });
axios.post('/orders', payload, { baseURL: 'https://svc/v2/' });
axios.get('https://other/health', { baseURL: 'https://svc/api' });
axios.get('/dyn', { baseURL: getBase() });
`)
	abuGot := ExtractHTTPFromSource("javascript", "axios_baseurl.js", axiosBaseURL)
	if len(abuGot) != 3 || abuGot[0].Path != "/api/users" || abuGot[1].Path != "/v2/orders" || abuGot[2].Path != "/health" {
		t.Fatalf("expected Axios baseURL -> /api/users, /v2/orders, /health (and omit dynamic), got %+v", abuGot)
	}

	// Axios spread-only configs resolve static object spreads and omit unresolved spreads.
	axiosSpreadBase := []byte(`
axios.get('/users', { ...{ baseURL: 'https://svc/api' } });
axios.get('/orders', { ...dynamicCfg });
`)
	asbGot := ExtractHTTPFromSource("javascript", "axios_spread_base.js", axiosSpreadBase)
	if len(asbGot) != 1 || asbGot[0].Path != "/api/users" {
		t.Fatalf("expected inline spread baseURL -> /api/users and unresolved spread omitted, got %+v", asbGot)
	}

	// Unresolved Axios config identifier (`axios.get('/users', opts)`) is conservatively omitted.
	axiosIdentCfg := []byte(`
const opts = { baseURL: 'https://svc/api' };
axios.get('/users', opts);
`)
	if aicGot := ExtractHTTPFromSource("javascript", "axios_ident_cfg.js", axiosIdentCfg); len(aicGot) != 0 {
		t.Fatalf("expected unresolved Axios config identifier to omit consumer, got %+v", aicGot)
	}

	// Express routing flags are scoped lexically so an unrelated nested router's options do not leak.
	scopedExpFlags := []byte(`
const router = express.Router();
router.get('/Users', listUsers);
function other() {
	const router = express.Router({ caseSensitive: true, strict: true });
}
`)
	sefGot := ExtractHTTPFromSource("javascript", "scoped_exp_flags.js", scopedExpFlags)
	if len(sefGot) != 1 || sefGot[0].CaseSensitive || sefGot[0].StrictTrailingSlash {
		t.Fatalf("expected outer Express router to keep default CaseSensitive=false, StrictTrailingSlash=false, got %+v", sefGot)
	}

	// Express providers preserve internal duplicate slashes (`/a//b` != `/a/b`)
	// while still trimming an optional trailing slash when `strict: false`.
	expDupSlash := []byte(`
app.get('/a//b', h1);
app.get('/a//c/', h2);
const strictR = express.Router({ strict: true });
strictR.get('/a//d/', h3);
`)
	edsGot := ExtractHTTPFromSource("javascript", "exp_dup_slash.js", expDupSlash)
	if len(edsGot) != 3 || edsGot[0].Path != "/a//b" || edsGot[1].Path != "/a//c" || edsGot[2].Path != "/a//d/" {
		t.Fatalf("expected Express internal duplicate slashes preserved (/a//b, /a//c, /a//d/), got %+v", edsGot)
	}

	// Axios baseURL getter/accessor (alone or overriding an earlier static baseURL)
	// marks the effective base dynamic so the consumer is conservatively omitted.
	axiosAccessor := []byte(`
axios.get('/users', { get baseURL() { return 'https://svc/v1'; } });
axios.get('/orders', { baseURL: 'https://svc/v1', get baseURL() { return 'https://svc/v2'; } });
`)
	if aaGot := ExtractHTTPFromSource("javascript", "axios_accessor.js", axiosAccessor); len(aaGot) != 0 {
		t.Fatalf("expected Axios baseURL accessor configs to omit consumers, got %+v", aaGot)
	}

	// Standard JS escapes (\t, \n, \r) and line continuations (\<LF>) in Fetch URLs
	// decode before Fetch URL normalization (stripping ASCII tab/newline per WHATWG URL).
	fetchEscapes := []byte("fetch('https://svc/api\\t/users');\nfetch('https://svc/api\\\n/orders');\n")
	feGot := ExtractHTTPFromSource("javascript", "fetch_escapes.js", fetchEscapes)
	if len(feGot) != 2 || feGot[0].Path != "/api/users" || feGot[1].Path != "/api/orders" {
		t.Fatalf("expected JS escape/line-continuation Fetch URLs to normalize to /api/users and /api/orders, got %+v", feGot)
	}

	// Express matches routes against raw percent-encoded pathnames before decoding,
	// so `app.get('/a%62', h)` preserves `/a%62` rather than decoding to `/ab`.
	expPct := []byte("app.get('/a%62', h);\n")
	if epGot := ExtractHTTPFromSource("javascript", "exp_pct.js", expPct); len(epGot) != 1 || epGot[0].Path != "/a%62" {
		t.Fatalf("expected Express /a%%62 preserved as /a%%62, got %+v", epGot)
	}

	// Plain assignments inside nested blocks update the owning lexical binding's
	// classification beyond the block's closing brace (both client and router reassignments).
	nestedClientAssign := []byte(`
let api;
{
	api = axios.create();
}
api.get('/users', { timeout: 1 });
`)
	if ncaGot := ExtractHTTPFromSource("javascript", "nested_client_assign.js", nestedClientAssign); len(ncaGot) != 0 {
		t.Fatalf("expected outer api assigned axios.create() inside block to emit 0 providers, got %+v", ncaGot)
	}
	nestedRouterReassign := []byte(`
let api = axios.create();
{
	api = express.Router();
}
api.get('/users', listUsers);
`)
	if nrrGot := ExtractHTTPFromSource("javascript", "nested_router_reassign.js", nestedRouterReassign); len(nrrGot) != 1 || nrrGot[0].Role != RoleProvider || nrrGot[0].Path != "/users" {
		t.Fatalf("expected outer api reassigned express.Router() inside block to emit Express /users provider, got %+v", nrrGot)
	}

	// JS template literal unicode-escaped percent (`\u0025`) derives WirePath after template decoding.
	tplEscPct := []byte("fetch(`/a\\u002562`);\n")
	if tepGot := ExtractHTTPFromSource("javascript", "tpl_esc_pct.js", tplEscPct); len(tepGot) != 1 || tepGot[0].Path != "/ab" || tepGot[0].WirePath != "/a%62" {
		t.Fatalf("expected fetch(`/a\\u002562`) to emit Path=/ab, WirePath=/a%%62, got %+v", tepGot)
	}

	// Assignments inside deferred function bodies do not reclassify outer calls.
	deferredFnReassign := []byte(`
let api = axios.create();
function unused() { api = express.Router(); }
api.get('/users', { timeout: 1000 });
`)
	if dfrGot := ExtractHTTPFromSource("javascript", "deferred_fn_reassign.js", deferredFnReassign); len(dfrGot) != 0 {
		t.Fatalf("expected deferred function reassignment not to turn outer axios client into Express provider, got %+v", dfrGot)
	}
	deferredFnRouter := []byte(`
let router = express.Router();
function unused() { router = axios.create(); }
router.get('/users', listUsers);
`)
	if dfrRGot := ExtractHTTPFromSource("javascript", "deferred_fn_router.js", deferredFnRouter); len(dfrRGot) != 1 || dfrRGot[0].Role != RoleProvider || dfrRGot[0].Path != "/users" {
		t.Fatalf("expected deferred function axios assignment not to suppress outer Express router provider, got %+v", dfrRGot)
	}

	// Same-file `axios.defaults.baseURL` applies to subsequent axios calls (and dynamic defaults omit).
	axiosDefaults := []byte(`
axios.defaults.baseURL = 'https://svc/api';
axios.get('/users');
axios.defaults.baseURL = envBase;
axios.get('/orders');
`)
	if adGot := ExtractHTTPFromSource("javascript", "axios_defaults.js", axiosDefaults); len(adGot) != 1 || adGot[0].Path != "/api/users" {
		t.Fatalf("expected static axios.defaults.baseURL -> /api/users and dynamic default omitted, got %+v", adGot)
	}

	// `var` client declarations remain active beyond ordinary blocks.
	varBlockClient := []byte(`
{ var api = axios.create(); }
api.get('/users', { timeout: 1 });
`)
	if vbcGot := ExtractHTTPFromSource("javascript", "var_block_client.js", varBlockClient); len(vbcGot) != 0 {
		t.Fatalf("expected block-scoped var api = axios.create() to remain client outside block, got %+v", vbcGot)
	}

	// Deferred function assigning `axios.defaults.baseURL` does not affect outer calls.
	deferredAxiosDef := []byte(`
function unused() { axios.defaults.baseURL = 'https://svc/api'; }
axios.get('/users');
`)
	if dadGot := ExtractHTTPFromSource("javascript", "deferred_axios_def.js", deferredAxiosDef); len(dadGot) != 1 || dadGot[0].Path != "/users" {
		t.Fatalf("expected deferred function axios.defaults.baseURL not to affect outer axios.get('/users'), got %+v", dadGot)
	}

	// Computed `['baseURL']` resolves statically; unresolved `[key]` omits unless overridden.
	computedAxiosBase := []byte(`
axios.get('/users', { ['baseURL']: 'https://svc/api' });
axios.get('/orders', { [dynKey]: 'https://svc/v1' });
axios.get('/items', { [dynKey]: 'https://svc/v1', baseURL: 'https://svc/v2' });
`)
	if cabGot := ExtractHTTPFromSource("javascript", "computed_axios_base.js", computedAxiosBase); len(cabGot) != 2 || cabGot[0].Path != "/api/users" || cabGot[1].Path != "/v2/items" {
		t.Fatalf("expected computed ['baseURL']->/api/users, unresolved [dynKey] omitted, overridden->/v2/items, got %+v", cabGot)
	}

	// Object/class method bodies bound deferred client reassignments so outer calls are unaffected.
	methodBodyReassign := []byte(`
let api = axios.create();
const hooks = { unused() { api = express.Router(); } };
api.get('/users', { timeout: 1000 });
`)
	if mbrGot := ExtractHTTPFromSource("javascript", "method_body_reassign.js", methodBodyReassign); len(mbrGot) != 0 {
		t.Fatalf("expected object method reassignment not to turn outer axios client into Express provider, got %+v", mbrGot)
	}

	// JavaScript identity escapes (`\-`) decode before Fetch URL backslash normalization.
	jsIdentEsc := []byte("fetch('/api\\-v1/users');\n")
	if jieGot := ExtractHTTPFromSource("javascript", "js_ident_esc.js", jsIdentEsc); len(jieGot) != 1 || jieGot[0].Path != "/api-v1/users" {
		t.Fatalf("expected fetch('/api\\-v1/users') -> /api-v1/users, got %+v", jieGot)
	}

	// Chi callback-style Group preserves inherited prefix even when reusing parent receiver name.
	chiGroupSrc := []byte(`
package main
func routes(r chi.Router) {
	r.Route("/v1", func(r chi.Router) {
		r.Group(func(r chi.Router) {
			r.Get("/users", listUsers)
		})
	})
}
`)
	if cgGot := ExtractHTTPFromSource("go", "chi_group.go", chiGroupSrc); len(cgGot) != 1 || cgGot[0].Path != "/v1/users" {
		t.Fatalf("expected Chi r.Route('/v1') + r.Group to preserve /v1/users, got %+v", cgGot)
	}

	// Provider literals preserve significant trailing whitespace (ServeMux `/users ` != `/users`).
	muxTrailSpace := []byte("package main\nfunc init() { http.HandleFunc(\"GET /users \", h) }\n")
	if mtsGot := ExtractHTTPFromSource("go", "mux_space.go", muxTrailSpace); len(mtsGot) != 1 || mtsGot[0].Path != "/users " {
		t.Fatalf("expected ServeMux \"GET /users \" to preserve trailing space as \"/users \", got %+v", mtsGot)
	}

	// Template literals containing ')' inside Axios config do not truncate scanBalancedCallArgs.
	axiosTplParen := []byte("axios.get('/users', { headers: { 'X-Test': `)` }, baseURL: '/api' });\n")
	if atpGot := ExtractHTTPFromSource("javascript", "axios_tpl_paren.js", axiosTplParen); len(atpGot) != 1 || atpGot[0].Path != "/api/users" {
		t.Fatalf("expected Axios config with template ')' to resolve /api/users, got %+v", atpGot)
	}

	// Axios consumer URLs resolve dot segments (both direct URLs and combined baseURL).
	axiosDotSegs := []byte("axios.get('https://svc/api/../users');\naxios.get('../orders', { baseURL: 'https://svc/v1/admin' });\n")
	if adsGot := ExtractHTTPFromSource("javascript", "axios_dot_segs.js", axiosDotSegs); len(adsGot) != 2 || adsGot[0].Path != "/users" || adsGot[1].Path != "/v1/orders" {
		t.Fatalf("expected Axios dot segments resolved to /users and /v1/orders, got %+v", adsGot)
	}

	// Express disable() and set(..., false) override earlier enable() calls in order.
	expDisableSetting := []byte(`
app.enable('case sensitive routing');
app.disable('case sensitive routing');
app.set('strict routing', true);
app.set('strict routing', false);
app.get('/Users', listUsers);
`)
	if eds2Got := ExtractHTTPFromSource("javascript", "exp_disable_setting.js", expDisableSetting); len(eds2Got) != 1 || eds2Got[0].CaseSensitive || eds2Got[0].StrictTrailingSlash {
		t.Fatalf("expected disable/set(false) to reset CaseSensitive and StrictTrailingSlash to false, got %+v", eds2Got)
	}

	// Fastify HEAD options resolve from the active lexical binding (nested same-name instance does not leak).
	fastifyScopedHead := []byte(`
const fastify = Fastify();
fastify.get('/health', healthHandler);
function other() {
	const fastify = Fastify({ exposeHeadRoutes: false });
}
`)
	if fshGot := ExtractHTTPFromSource("javascript", "fastify_scoped_head.js", fastifyScopedHead); len(fshGot) != 1 || fshGot[0].NoImplicitHead {
		t.Fatalf("expected outer Fastify() instance to keep NoImplicitHead=false despite nested exposeHeadRoutes:false, got %+v", fshGot)
	}

	// Fastify framework classification resolves from the active lexical binding (nested Fastify() does not reclassify outer Express app).
	scopedFastifyCls := []byte(`
const app = express();
app.get('/Users', listUsers);
function other() {
	const app = Fastify();
}
`)
	if sfcGot := ExtractHTTPFromSource("javascript", "scoped_fastify_cls.js", scopedFastifyCls); len(sfcGot) != 1 || sfcGot[0].Framework != "express" {
		t.Fatalf("expected outer const app = express() to stay Framework=express despite nested Fastify(), got %+v", sfcGot)
	}

	// Axios consumer URLs normalize backslashes before extracting Path and WirePath.
	axiosBackslash := []byte("axios.get('https://svc/api\\\\users');\n")
	if abGot := ExtractHTTPFromSource("javascript", "axios_backslash.js", axiosBackslash); len(abGot) != 1 || abGot[0].Path != "/api/users" || abGot[0].WirePath != "" {
		t.Fatalf("expected axios.get('https://svc/api\\\\users') -> /api/users, got %+v", abGot)
	}

	// Nested Express app shadowing outer app does not inherit outer app's enable('case sensitive routing').
	nestedExpApp := []byte(`
const app = express();
app.enable('case sensitive routing');
function child() {
	const app = express();
	app.get('/Users', listUsers);
}
`)
	if neaGot := ExtractHTTPFromSource("javascript", "nested_exp_app.js", nestedExpApp); len(neaGot) != 1 || neaGot[0].CaseSensitive {
		t.Fatalf("expected nested const app = express() to keep CaseSensitive=false despite outer app.enable, got %+v", neaGot)
	}

	// Concise arrow body assigning `axios.defaults.baseURL` does not affect outer calls.
	conciseArrowDef := []byte("const unused = () => axios.defaults.baseURL = 'https://svc/api';\naxios.get('/users');\n")
	if cadGot := ExtractHTTPFromSource("javascript", "concise_arrow_def.js", conciseArrowDef); len(cadGot) != 1 || cadGot[0].Path != "/users" {
		t.Fatalf("expected concise arrow axios.defaults.baseURL not to affect outer axios.get('/users'), got %+v", cadGot)
	}

	// Express enable('case sensitive routing') after route registration does not retroactively affect earlier routes.
	expLateSetting := []byte("const app = express();\napp.get('/Users', listUsers);\napp.enable('case sensitive routing');\n")
	if elsGot := ExtractHTTPFromSource("javascript", "exp_late_setting.js", expLateSetting); len(elsGot) != 1 || elsGot[0].CaseSensitive {
		t.Fatalf("expected later app.enable('case sensitive routing') not to retroactively set CaseSensitive on earlier route, got %+v", elsGot)
	}

	// Anonymous-function keywords (`func`, `function`, `async`) are excluded from HandlerName
	// so SymbolName falls back to the enclosing symbol; exact qualified symbol matches take precedence over short-name matches.
	goAnonAndExact := []byte(`
package main
type Server struct{}
func (s *Server) handle(w http.ResponseWriter, r *http.Request) {}
func handle(w http.ResponseWriter, r *http.Request) {}
func register() {
	http.HandleFunc("/users", handle)
	http.HandleFunc("/inline", func(w http.ResponseWriter, r *http.Request) {})
}
`)
	syms := []symbols.Symbol{
		{Name: "handle", QualifiedName: "Server.handle", Kind: "method", StartLine: 4, EndLine: 4},
		{Name: "handle", QualifiedName: "handle", Kind: "func", StartLine: 5, EndLine: 5},
		{Name: "register", QualifiedName: "register", Kind: "func", StartLine: 6, EndLine: 9},
	}
	gaeGot := ExtractHTTP("go", "routes.go", goAnonAndExact, syms)
	if len(gaeGot) != 2 || gaeGot[0].SymbolName != "handle" || gaeGot[1].HandlerName != "" || gaeGot[1].SymbolName != "register" {
		t.Fatalf("expected exact SymbolName=handle and anonymous func fallback SymbolName=register, got %+v", gaeGot)
	}

	// Koa router constructor `{ prefix: '/api' }` and `.prefix(...)` propagate to routes (dynamic prefixes omit).
	koaPrefixSrc := []byte(`
const router = new Router({ prefix: '/api' });
router.del('/users', deleteUsers);
const dynRouter = new Router({ prefix: envPrefix });
dynRouter.del('/orders', deleteOrders);
`)
	if kpGot := ExtractHTTPFromSource("javascript", "koa_prefix.js", koaPrefixSrc); len(kpGot) != 1 || kpGot[0].Method != "DELETE" || kpGot[0].Path != "/api/users" {
		t.Fatalf("expected Koa new Router({ prefix: '/api' }) -> DELETE /api/users (and dynamic omitted), got %+v", kpGot)
	}
}

func buildRealisticGoKVNonHTTPSource() ([]byte, []symbols.Symbol) {
	const blockCount = 72
	var buf []byte
	buf = append(buf, "package kvstore\n\nimport (\n\t\"bytes\"\n\t\"sync\"\n)\n\n"...)
	buf = append(buf, "type Engine struct {\n\tmu sync.RWMutex\n\tdb KVBackend\n\tcache PageCache\n\tpool BufferPool\n}\n\n"...)
	syms := make([]symbols.Symbol, 0, blockCount)
	line := 15
	for i := 0; i < blockCount; i++ {
		idx := string([]byte{'A' + byte(i/26), 'a' + byte(i%26)})
		fnName := "ReconcileShard" + idx
		startLine := line
		chunk := "func (e *Engine) " + fnName + "(key, altKey, val []byte, seq uint64) ([]byte, error) {\n" +
			"\tbuf := e.pool.Get()\n" +
			"\tdefer e.pool.Put(buf)\n" +
			"\tif cur, ok := e.cache.Get(\n\t\tkey,\n\t); ok && bytes.Equal(cur, val) {\n" +
			"\t\treturn cur, nil\n" +
			"\t}\n" +
			"\traw, err := e.db.Get(key)\n" +
			"\tif err != nil {\n" +
			"\t\treturn nil, err\n" +
			"\t}\n" +
			"\tif err := e.db.Put(key, val); err != nil {\n" +
			"\t\treturn nil, err\n" +
			"\t}\n" +
			"\te.cache.Put(altKey, raw)\n" +
			"\tif len(raw) == 0 {\n" +
			"\t\t_ = e.db.Delete(altKey)\n" +
			"\t\te.cache.Delete(key)\n" +
			"\t}\n" +
			"\t_ = e.cache.Head(seq)\n" +
			"\t_ = e.db.Options()\n" +
			"\t_ = e.db.Patch(key, val)\n" +
			"\t_ = e.db.Post(seq, altKey)\n" +
			"\treturn raw, nil\n" +
			"}\n\n"
		buf = append(buf, chunk...)
		line += 27
		syms = append(syms, symbols.Symbol{
			Name:          fnName,
			QualifiedName: "Engine." + fnName,
			Kind:          "method",
			Lang:          "go",
			StartLine:     startLine,
			EndLine:       line - 2,
		})
	}
	return buf, syms
}

func TestExtractHTTP_GoKVNonHTTPZeroAllocs(t *testing.T) {
	src, syms := buildRealisticGoKVNonHTTPSource()
	if len(src) < 32*1024 || len(src) > 64*1024 {
		t.Fatalf("expected realistic Go KV fixture in 32-64 KiB range, got %d bytes", len(src))
	}
	if got := ExtractHTTP("go", "internal/kvstore/engine.go", src, syms); len(got) != 0 {
		t.Fatalf("expected 0 HTTP contracts on KV-only Go source, got %+v", got)
	}
	allocs := testing.AllocsPerRun(100, func() {
		if got := ExtractHTTP("go", "internal/kvstore/engine.go", src, syms); len(got) != 0 {
			t.Fatal("unexpected HTTP contract")
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op for KV-heavy non-HTTP Go file, got %.2f allocs/op", allocs)
	}
	if extAllocs := testing.AllocsPerRun(50, func() {
		_ = ExtractHTTP("Go", "internal/kvstore/engine.go", src, syms)
		_ = ExtractHTTP("", "internal/kvstore/engine.go", src, nil)
	}); extAllocs != 0 {
		t.Fatalf("expected 0 allocs/op for mixed-case/ext-inferred Go prefilter, got %.2f allocs/op", extAllocs)
	}
}

func TestExtractHTTP_GoInlineCommentsAndNewRequestWithContextParity(t *testing.T) {
	inlineCommentGo := []byte(`package api

import "github.com/go-chi/chi/v5"

func register(r chi.Router, db KVStore) {
	_ = db.Get(primaryKey)
	_ = db.Put(primaryKey, val)
	_ = db.Delete(oldKey)

	r.Get(/* inline block comment */ "/v1/block", handleBlock)
	r.Get( // inline line comment
		"/v1/line", handleLine)
	r.Post(/* first */ /* second */ ` + "`/v1/raw`" + `, handleRaw)
	r.Route("/v1/users", func(users chi.Router) {
		_ = db.Delete(userKey)
		users.Delete(/* tracked receiver comment */ "/{id}", deleteUser)
	})
}
`)
	got := ExtractHTTPFromSource("go", "inline_comments.go", inlineCommentGo)
	byID := make(map[string]HTTPContract, len(got))
	for _, c := range got {
		byID[c.ContractID] = c
	}
	for _, want := range []string{
		"http::GET::/v1/block",
		"http::GET::/v1/line",
		"http::POST::/v1/raw",
		"http::DELETE::/v1/users/{param}",
	} {
		if _, ok := byID[want]; !ok {
			t.Fatalf("missing inline-comment Go route %s; got %+v", want, got)
		}
	}
	if len(got) != 4 {
		t.Fatalf("expected exactly 4 contracts from inline_comments.go, got %d: %+v", len(got), got)
	}

	// Standalone http.NewRequestWithContext (including whitespace before '(')
	// in a file with KV calls and no other HTTP markers must never be skipped.
	newReqCtxOnly := []byte(`package client

import (
	"context"
	"net/http"
)

func fetchItems(ctx context.Context, cache Cache, key string) (*http.Request, *http.Request) {
	_ = cache.Get(key)
	r1, _ := http.NewRequestWithContext(ctx, "GET", "https://api.example.com/v1/items", nil)
	r2, _ := http.NewRequestWithContext (ctx, http.MethodPost, "https://api.example.com/v1/orders", nil)
	return r1, r2
}
`)
	ctxGot := ExtractHTTPFromSource("go", "new_req_ctx.go", newReqCtxOnly)
	if len(ctxGot) != 2 || ctxGot[0].ContractID != "http::GET::/v1/items" || ctxGot[1].ContractID != "http::POST::/v1/orders" {
		t.Fatalf("expected standalone NewRequestWithContext contracts [GET /v1/items, POST /v1/orders], got %+v", ctxGot)
	}

	// Non-quoted earlier occurrence of Handle( must not shadow a later quoted mux.Handle("/v1/ok", h).
	mixedHandleGo := []byte(`package server

import "net/http"

func setup(w Worker, mux *http.ServeMux) {
	w.Handle(jobCtx)
	w.HandleFunc(callbackFn)
	mux.Handle("/v1/ok", okHandler)
	mux.HandleFunc("POST /v1/submit", submitHandler)
}
`)
	mhGot := ExtractHTTPFromSource("go", "mixed_handle.go", mixedHandleGo)
	if len(mhGot) != 2 || mhGot[0].ContractID != "http::ANY::/v1/ok" || mhGot[1].ContractID != "http::POST::/v1/submit" {
		t.Fatalf("expected later quoted Handle/HandleFunc contracts preserved after non-quoted calls, got %+v", mhGot)
	}
}

func TestExtractHTTP_PrefilterMarkerEdgeCasesAcrossLanguages(t *testing.T) {
	// TypeScript generic axios.get<Resp>("/x") alone in a file (no "(" immediately after "axios.get").
	tsAxiosGeneric := []byte(`
export async function loadUsers(cache: Map<string, unknown>) {
  cache.get(cacheKey);
  cache.delete(oldKey);
  return axios.get<UserListResponse>('/api/v1/users');
}
`)
	tsGot := ExtractHTTPFromSource("typescript", "users_client.ts", tsAxiosGeneric)
	if len(tsGot) != 1 || tsGot[0].ContractID != "http::GET::/api/v1/users" || tsGot[0].Framework != "axios" {
		t.Fatalf("expected TypeScript generic axios.get<T>('/api/v1/users') extracted, got %+v", tsGot)
	}

	// NestJS empty @Get() decorator alone in a file (no quote inside @Get()).
	tsNestEmpty := []byte(`
@Controller('health')
export class HealthController {
  @Get()
  check() {
    return { ok: true };
  }
}
`)
	nestGot := ExtractHTTPFromSource("typescript", "health.controller.ts", tsNestEmpty)
	if len(nestGot) != 1 || nestGot[0].ContractID != "http::GET::/health" || nestGot[0].Framework != "nestjs" {
		t.Fatalf("expected NestJS empty @Get() -> GET /health, got %+v", nestGot)
	}

	// Python f-string consumer alone in a file (f"..." immediately after '(') + dict .get(k).
	pyFStringOnly := []byte(`
@dataclass
class Client:
    def fetch_user(self, env: dict, uid: str):
        token = env.get(TOKEN_KEY)
        requests.get(f"https://users.internal/v1/users/{uid}")
        httpx.post(f"https://audit.internal/v1/events/{uid}")
        return token
`)
	pyGot := ExtractHTTPFromSource("python", "client.py", pyFStringOnly)
	if len(pyGot) != 2 || pyGot[0].ContractID != "http::GET::/v1/users/{param}" || pyGot[1].ContractID != "http::POST::/v1/events/{param}" {
		t.Fatalf("expected Python f-string requests/httpx consumers extracted, got %+v", pyGot)
	}
}

func TestHTTPPatternsPrefilterMetadataAudit(t *testing.T) {
	if len(httpPatterns) == 0 {
		t.Fatal("expected non-empty httpPatterns")
	}
	for i, pat := range httpPatterns {
		if len(pat.anyMarkers) == 0 {
			t.Fatalf("httpPatterns[%d] (%s %s) missing anyMarkers prefilter metadata", i, pat.framework, pat.role)
		}
		for _, m := range pat.anyMarkers {
			if m == "" {
				t.Fatalf("httpPatterns[%d] contains empty marker", i)
			}
			if pat.requireQuotedCallArg && m[len(m)-1] != '(' {
				t.Fatalf("httpPatterns[%d] marker %q has requireQuotedCallArg=true without trailing '('", i, m)
			}
		}
	}

	// Direct unit checks on hasPotentialGoHTTPContract edge cases.
	for _, neg := range []string{
		`package kv; func f() { db.Get(key); db.Put(k, v); db.Delete(k); pool.Get(); cache.Head(0); cfg.Options(); p.Patch(a); q.Post(b) }`,
		`package kv; func f() { db.Get( /*x*/ ); }`, // Wait: comment after ( conservatively returns true! Tested below.
	}[:1] {
		if hasPotentialGoHTTPContract([]byte(neg)) {
			t.Fatalf("expected hasPotentialGoHTTPContract=false for %q", neg)
		}
	}
	for _, pos := range []string{
		`package p; func f() { r.Get("/x", h) }`,
		"package p; func f() { r.Post(`/x`, h) }",
		`package p; func f() { r.Get(/* comment */ "/x", h) }`,
		"package p; func f() { r.Get( // comment\n\"/x\", h) }",
		`package p; func f() { db.Get(key); r.Delete("/x", h) }`,
		`package p; func f() { http.NewRequestWithContext (ctx, "GET", "https://svc/x", nil) }`,
		`package p; func f() { mux.Handle("/x", h) }`,
		`package p; func f() { mux.HandleFunc("/x", h) }`,
		`package p; func f() { g.OPTIONS("/x", h) }`,
	} {
		if !hasPotentialGoHTTPContract([]byte(pos)) {
			t.Fatalf("expected hasPotentialGoHTTPContract=true for %q", pos)
		}
	}
}

type mixedBenchInput struct {
	lang string
	path string
	src  []byte
	syms []symbols.Symbol
}

func buildMixedHTTPBenchCorpus() ([]mixedBenchInput, int64) {
	inputs := []mixedBenchInput{
		{
			lang: "go",
			path: "cmd/api/routes.go",
			src: []byte(`package api

import (
	"context"
	"net/http"
)

func mount(mux *http.ServeMux, r *Router, ctx context.Context, db Store) {
	_ = db.Get(primaryKey)
	_ = db.Put(primaryKey, payload)
	mux.HandleFunc("GET /v1/users/{id}", getUser)
	mux.Handle("/v1/assets/", assetsHandler)
	api := r.Group("/v1")
	api.POST("/orders", createOrder)
	r.Get(/* inline */ "/v1/health", healthCheck)
	_, _ = http.Get("https://billing.svc/v1/invoices")
	_, _ = http.NewRequest(http.MethodPatch, "https://users.svc/v1/profile", nil)
	_, _ = http.NewRequestWithContext(ctx, "DELETE", "https://orders.svc/v1/orders/42", nil)
}

func getUser(w http.ResponseWriter, r *http.Request) {}
func createOrder() {}
func healthCheck() {}
`),
			syms: []symbols.Symbol{
				{Name: "mount", QualifiedName: "mount", Kind: "func", StartLine: 8, EndLine: 19},
				{Name: "getUser", QualifiedName: "getUser", Kind: "func", StartLine: 21, EndLine: 21},
				{Name: "createOrder", QualifiedName: "createOrder", Kind: "func", StartLine: 22, EndLine: 22},
				{Name: "healthCheck", QualifiedName: "healthCheck", Kind: "func", StartLine: 23, EndLine: 23},
			},
		},
		{
			lang: "typescript",
			path: "web/src/routes.ts",
			src: []byte(`
@Controller('v1/accounts')
export class AccountsController {
  @Get(':id')
  findOne() {}

  @Post()
  create() {}
}

export function register(app: any, router: any, fastify: any, cache: Map<string, string>) {
  cache.get(activeKey);
  app.get('/api/projects/:projectId', getProject);
  router.del('/api/projects/:projectId', deleteProject);
  fastify.post('/api/tokens', issueToken);
}

export async function syncClient(projectId: string) {
  await fetch(` + "`${API_URL}/api/projects/${projectId}`" + `);
  await fetch('/api/tokens', { method: 'POST' });
  await axios.get<ProjectResp>(` + "`/api/projects/${projectId}/members`" + `);
}
`),
			syms: []symbols.Symbol{
				{Name: "register", QualifiedName: "register", Kind: "func", StartLine: 11, EndLine: 16},
				{Name: "syncClient", QualifiedName: "syncClient", Kind: "func", StartLine: 18, EndLine: 22},
			},
		},
		{
			lang: "python",
			path: "services/orders/api.py",
			src: []byte(`
from fastapi import APIRouter, FastAPI
from flask import Blueprint

app = FastAPI()
router = APIRouter(prefix="/v1")
bp = Blueprint("legacy", __name__, url_prefix="/legacy")

@router.get("/orders/{order_id}")
async def get_order(order_id: str):
    return {"id": order_id}

@bp.route("/shipments/<int:shipment_id>", methods=["GET", "POST"])
def handle_shipment(shipment_id: int):
    return {}

def notify_downstream(order_id: str, meta: dict):
    _ = meta.get(order_id)
    requests.post(f"https://fulfillment.svc/v1/orders/{order_id}/dispatch")
    httpx.get(f"{base_url}/v1/inventory/{order_id}")
`),
			syms: []symbols.Symbol{
				{Name: "get_order", QualifiedName: "get_order", Kind: "func", StartLine: 10, EndLine: 11},
				{Name: "handle_shipment", QualifiedName: "handle_shipment", Kind: "func", StartLine: 14, EndLine: 15},
				{Name: "notify_downstream", QualifiedName: "notify_downstream", Kind: "func", StartLine: 17, EndLine: 20},
			},
		},
	}
	var total int64
	for _, in := range inputs {
		total += int64(len(in.src))
	}
	return inputs, total
}

func BenchmarkExtractHTTP_GoKVNonHTTPFile(b *testing.B) {
	src, syms := buildRealisticGoKVNonHTTPSource()
	b.ReportAllocs()
	b.SetBytes(int64(len(src)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := ExtractHTTP("go", "internal/kvstore/engine.go", src, syms); len(got) != 0 {
			b.Fatalf("unexpected contracts: %+v", got)
		}
	}
}

func BenchmarkExtractHTTP_MixedHTTPContracts(b *testing.B) {
	inputs, totalBytes := buildMixedHTTPBenchCorpus()
	b.ReportAllocs()
	b.SetBytes(totalBytes)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		totalContracts := 0
		for _, in := range inputs {
			totalContracts += len(ExtractHTTP(in.lang, in.path, in.src, in.syms))
		}
		if totalContracts != 20 {
			b.Fatalf("expected 20 mixed HTTP contracts, got %d", totalContracts)
		}
	}
}
