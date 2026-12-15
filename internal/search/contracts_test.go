package search_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	ingestcontracts "github.com/tree-db/treedb-repo-mcp/internal/ingest/contracts"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func openContractSearchStore(t *testing.T) *store.Store {
	t.Helper()
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestMatchContracts_SingleRepoAndWildcard(t *testing.T) {
	st := openContractSearchStore(t)

	goSrc := []byte(`package api
func initRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/users/{id}", getUser)
	mux.HandleFunc("/v1/health", healthCheck)
	mux.HandleFunc("POST /v1/orphan", orphanHandler)
}
`)
	tsSrc := []byte(`
export async function load(id: string) {
  await fetch(` + "`${API_URL}/v1/users/${id}`" + `);
  await axios.get('/v1/health');
  await fetch('/v1/missing', { method: 'DELETE' });
}
`)

	if err := st.ReplaceFileContracts("api/routes.go", ingestcontracts.ExtractHTTP("go", "api/routes.go", goSrc, nil)); err != nil {
		t.Fatalf("ReplaceFileContracts(go): %v", err)
	}
	if err := st.ReplaceFileContracts("web/client.ts", ingestcontracts.ExtractHTTP("typescript", "web/client.ts", tsSrc, nil)); err != nil {
		t.Fatalf("ReplaceFileContracts(ts): %v", err)
	}

	eng := search.NewEngine(st)
	report, err := eng.MatchContracts("acme/monorepo")
	if err != nil {
		t.Fatalf("MatchContracts: %v", err)
	}

	if report.TotalProviders != 3 || report.TotalConsumers != 3 {
		t.Fatalf("totals = (%d prov, %d cons), want (3, 3)", report.TotalProviders, report.TotalConsumers)
	}
	if len(report.Bridges) != 2 {
		t.Fatalf("expected 2 bridges (exact + ANY wildcard), got %d: %+v", len(report.Bridges), report.Bridges)
	}
	if len(report.UnmatchedProviders) != 1 || report.UnmatchedProviders[0].Path != "/v1/orphan" {
		t.Fatalf("expected 1 unmatched provider (/v1/orphan), got %+v", report.UnmatchedProviders)
	}
	if len(report.UnmatchedConsumers) != 1 || report.UnmatchedConsumers[0].Path != "/v1/missing" {
		t.Fatalf("expected 1 unmatched consumer (/v1/missing), got %+v", report.UnmatchedConsumers)
	}

	byPath := make(map[string]search.ContractBridge)
	for _, b := range report.Bridges {
		byPath[b.Path] = b
	}
	if b, ok := byPath["/v1/users/{param}"]; !ok || b.MatchKind != "exact" || b.CrossRepo {
		t.Fatalf("unexpected exact bridge: %+v", b)
	}
	if b, ok := byPath["/v1/health"]; !ok || b.MatchKind != "any_method" || b.Method != "GET" {
		t.Fatalf("unexpected ANY wildcard bridge: %+v", b)
	}
}

func TestCrossRepoContractBridges_AndLookupContract(t *testing.T) {
	backendStore := openContractSearchStore(t)
	frontendStore := openContractSearchStore(t)
	pythonWorkerStore := openContractSearchStore(t)

	// Repo B (Go backend): provides GET /v1/users/{id}, ANY /v1/events, and subtree /v1/tools/
	backendSrc := []byte(`package server
func mount(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/users/{id}", getUser)
	mux.HandleFunc("/v1/events", handleEvents)
	mux.HandleFunc("POST /v1/tools/", runTool)
}
`)
	if err := backendStore.ReplaceFileContracts("server/routes.go", ingestcontracts.ExtractHTTP("go", "server/routes.go", backendSrc, nil)); err != nil {
		t.Fatalf("backend ReplaceFileContracts: %v", err)
	}

	// Repo A (TS frontend): consumes GET /v1/users/:userId and POST /v1/tools/:name
	frontendSrc := []byte(`
export async function run(userId: string, tool: string) {
  await fetch(` + "`${API_URL}/v1/users/${userId}`" + `);
  await fetch(` + "`/v1/tools/${tool}`" + `, { method: 'POST' });
}
`)
	if err := frontendStore.ReplaceFileContracts("src/api.ts", ingestcontracts.ExtractHTTP("typescript", "src/api.ts", frontendSrc, nil)); err != nil {
		t.Fatalf("frontend ReplaceFileContracts: %v", err)
	}

	// Repo C (Python worker): consumes POST /v1/events (matches ANY provider) and exposes its own internal route
	workerSrc := []byte(`
@app.get("/internal/ping")
def ping():
    return "ok"

def publish():
    requests.post("https://backend.svc/v1/events")
    httpx.get("http://localhost:8000/internal/ping")
`)
	if err := pythonWorkerStore.ReplaceFileContracts("worker/main.py", ingestcontracts.ExtractHTTP("python", "worker/main.py", workerSrc, nil)); err != nil {
		t.Fatalf("worker ReplaceFileContracts: %v", err)
	}

	stores := []search.RepoContractStore{
		{Repo: "acme/backend", Store: backendStore},
		{Repo: "acme/frontend", Store: frontendStore},
		{Repo: "acme/worker", Store: pythonWorkerStore},
	}

	// CrossRepoOnly=true should link frontend->backend and worker->backend, excluding worker's self-call /internal/ping.
	report, err := search.CrossRepoContractBridges(stores, search.CrossRepoMatchOptions{
		CrossRepoOnly: true,
	})
	if err != nil {
		t.Fatalf("CrossRepoContractBridges: %v", err)
	}
	if len(report.Bridges) != 3 {
		t.Fatalf("expected 3 cross-repo bridges (exact, any_method, subtree), got %d: %+v", len(report.Bridges), report.Bridges)
	}

	seenKinds := make(map[string]search.ContractBridge)
	for _, b := range report.Bridges {
		if !b.CrossRepo {
			t.Fatalf("expected CrossRepo=true on bridge %+v", b)
		}
		seenKinds[b.MatchKind] = b
	}
	if b, ok := seenKinds["exact"]; !ok || b.Provider.Repo != "acme/backend" || b.Consumer.Repo != "acme/frontend" {
		t.Fatalf("missing/wrong exact cross-repo bridge: %+v", seenKinds)
	}
	if b, ok := seenKinds["any_method"]; !ok || b.Provider.Repo != "acme/backend" || b.Consumer.Repo != "acme/worker" || b.Method != "POST" {
		t.Fatalf("missing/wrong any_method cross-repo bridge: %+v", seenKinds)
	}
	if b, ok := seenKinds["subtree"]; !ok || b.Provider.Repo != "acme/backend" || b.Consumer.Repo != "acme/frontend" || b.Path != "/v1/tools/{param}" {
		t.Fatalf("missing/wrong subtree cross-repo bridge: %+v", seenKinds)
	}

	// LookupContract by canonical ID across all stores.
	lookup, err := search.LookupContract(stores, "", "http::POST::/v1/events")
	if err != nil {
		t.Fatalf("LookupContract(POST /v1/events): %v", err)
	}
	if len(lookup.Providers) != 1 || lookup.Providers[0].Repo != "acme/backend" {
		t.Fatalf("expected 1 ANY provider from acme/backend, got %+v", lookup.Providers)
	}
	if len(lookup.Consumers) != 1 || lookup.Consumers[0].Repo != "acme/worker" {
		t.Fatalf("expected 1 POST consumer from acme/worker, got %+v", lookup.Consumers)
	}
	if len(lookup.Bridges) != 1 || lookup.Bridges[0].MatchKind != "any_method" {
		t.Fatalf("expected 1 any_method bridge in lookup, got %+v", lookup.Bridges)
	}

	// LookupContract for subtree child path finds parent subtree provider.
	subLookup, err := search.LookupContract(stores, "POST", "/v1/tools/:name")
	if err != nil {
		t.Fatalf("LookupContract(subtree): %v", err)
	}
	if len(subLookup.Providers) != 1 || !subLookup.Providers[0].Subtree || len(subLookup.Bridges) != 1 {
		t.Fatalf("expected subtree provider + bridge, got %+v", subLookup)
	}
}

func TestMatchContracts_RootSubtreeCatchAllAndServeMuxHead(t *testing.T) {
	st := openContractSearchStore(t)

	goProvSrc := []byte(`package server
func mount(mux *http.ServeMux) {
	mux.HandleFunc("/", rootHandler)
	mux.HandleFunc("GET /health", healthHandler)
	mux.HandleFunc("GET /docs/", docsHandler)
	mux.HandleFunc("GET /files/{path...}", filesHandler)
	mux.HandleFunc("GET /single/{id}", singleHandler)
}
`)
	expressProvSrc := []byte(`
app.get('/express-health', expressHealth);
`)
	goConsSrc := []byte(`package client
func probe() {
	_, _ = http.Get("https://svc/about")
	_, _ = http.Head("https://svc/health")
	_, _ = http.Head("https://svc/docs/intro")
	_, _ = http.Get("https://svc/files/a/b")
	_, _ = http.Get("https://svc/single/a/b")
	_, _ = http.Head("https://svc/express-health")
}
`)

	if err := st.ReplaceFileContracts("server/routes.go", ingestcontracts.ExtractHTTPFromSource("go", "server/routes.go", goProvSrc)); err != nil {
		t.Fatalf("ReplaceFileContracts(goProv): %v", err)
	}
	if err := st.ReplaceFileContracts("server/express.ts", ingestcontracts.ExtractHTTPFromSource("typescript", "server/express.ts", expressProvSrc)); err != nil {
		t.Fatalf("ReplaceFileContracts(express): %v", err)
	}
	if err := st.ReplaceFileContracts("client/probe.go", ingestcontracts.ExtractHTTPFromSource("go", "client/probe.go", goConsSrc)); err != nil {
		t.Fatalf("ReplaceFileContracts(goCons): %v", err)
	}

	eng := search.NewEngine(st)
	report, err := eng.MatchContracts("acme/app")
	if err != nil {
		t.Fatalf("MatchContracts: %v", err)
	}

	hasBridge := func(provHandler, consPath, method, matchKind string) bool {
		for _, b := range report.Bridges {
			if b.Provider.HandlerName == provHandler && b.Consumer.Path == consPath && b.Method == method && b.MatchKind == matchKind {
				return true
			}
		}
		return false
	}

	// 1. Root provider "/" matches descendant "/about" as subtree.
	if !hasBridge("rootHandler", "/about", "GET", "subtree") {
		t.Fatalf("expected root '/' provider to bridge to /about; bridges=%+v", report.Bridges)
	}
	rootLookup, err := eng.LookupContract("acme/app", "GET", "/about")
	if err != nil {
		t.Fatalf("LookupContract(GET /about): %v", err)
	}
	if len(rootLookup.Providers) != 1 || rootLookup.Providers[0].Path != "/" || len(rootLookup.Bridges) != 1 {
		t.Fatalf("expected LookupContract(GET /about) to find root subtree provider, got %+v", rootLookup)
	}

	// 2. ServeMux GET /health matches HEAD /health with bridge method HEAD.
	if !hasBridge("healthHandler", "/health", "HEAD", "exact") {
		t.Fatalf("expected net/http GET /health to bridge to HEAD /health with method HEAD; bridges=%+v", report.Bridges)
	}
	headLookup, err := eng.LookupContract("acme/app", "HEAD", "/health")
	if err != nil {
		t.Fatalf("LookupContract(HEAD /health): %v", err)
	}
	foundHealthProv := false
	for _, p := range headLookup.Providers {
		if p.HandlerName == "healthHandler" {
			foundHealthProv = true
		}
	}
	if !foundHealthProv {
		t.Fatalf("expected LookupContract(HEAD /health) to include net/http GET provider, got %+v", headLookup.Providers)
	}

	// 3. ServeMux GET /docs/ matches HEAD /docs/intro as subtree with bridge method HEAD.
	if !hasBridge("docsHandler", "/docs/intro", "HEAD", "subtree") {
		t.Fatalf("expected net/http GET /docs/ to bridge to HEAD /docs/intro with method HEAD; bridges=%+v", report.Bridges)
	}

	// 4. Express GET /express-health also implicitly serves HEAD /express-health.
	if !hasBridge("expressHealth", "/express-health", "HEAD", "exact") {
		t.Fatalf("expected Express GET /express-health to bridge to HEAD /express-health; bridges=%+v", report.Bridges)
	}
	expHeadLookup, err := eng.LookupContract("acme/app", "HEAD", "/express-health")
	if err != nil {
		t.Fatalf("LookupContract(HEAD /express-health): %v", err)
	}
	foundExpressProv := false
	for _, p := range expHeadLookup.Providers {
		if p.HandlerName == "expressHealth" {
			foundExpressProv = true
		}
	}
	if !foundExpressProv {
		t.Fatalf("expected LookupContract(HEAD /express-health) to include Express GET provider, got %+v", expHeadLookup.Providers)
	}

	// 5. Go 1.22 named catch-all /files/{path...} matches /files/a/b, while single-segment /single/{id} does NOT match /single/a/b.
	if !hasBridge("filesHandler", "/files/a/b", "GET", "subtree") {
		t.Fatalf("expected /files/{path...} catch-all to bridge to /files/a/b; bridges=%+v", report.Bridges)
	}
	if hasBridge("singleHandler", "/single/a/b", "GET", "subtree") || hasBridge("singleHandler", "/single/a/b", "GET", "exact") {
		t.Fatalf("single-segment /single/{id} must not match /single/a/b; bridges=%+v", report.Bridges)
	}
	catchAllLookup, err := eng.LookupContract("acme/app", "GET", "/files/a/b")
	if err != nil {
		t.Fatalf("LookupContract(GET /files/a/b): %v", err)
	}
	foundFilesProv := false
	for _, p := range catchAllLookup.Providers {
		if p.HandlerName == "filesHandler" && p.Subtree {
			foundFilesProv = true
		}
	}
	if !foundFilesProv {
		t.Fatalf("expected LookupContract(GET /files/a/b) to find /files/{path...} provider, got %+v", catchAllLookup.Providers)
	}
}

func TestCrossRepoContractBridges_ConcreteConsumerMatchesParameterizedProvider(t *testing.T) {
	backendSt := openContractSearchStore(t)
	frontendSt := openContractSearchStore(t)

	// Provider registers parameterized routes `/users/{id}` and `/orgs/{org}/repos/{repo}`.
	backendSrc := []byte(`package api
import "github.com/gin-gonic/gin"
func mount(r *gin.Engine) {
	r.GET("/users/:id", getUser)
	r.GET("/orgs/:org/repos/:repo", getRepo)
}
`)
	if err := backendSt.ReplaceFileContracts("api.go", ingestcontracts.ExtractHTTPFromSource("go", "api.go", backendSrc)); err != nil {
		t.Fatalf("store backend contracts: %v", err)
	}

	// Consumer calls concrete URLs `/users/42` and `/orgs/acme/repos/treedb`.
	frontendSrc := []byte(`
export async function load() {
	await fetch('/users/42');
	await fetch('/orgs/acme/repos/treedb');
}
`)
	if err := frontendSt.ReplaceFileContracts("client.ts", ingestcontracts.ExtractHTTPFromSource("typescript", "client.ts", frontendSrc)); err != nil {
		t.Fatalf("store frontend contracts: %v", err)
	}

	stores := []search.RepoContractStore{
		{Repo: "acme/backend", Store: backendSt},
		{Repo: "acme/frontend", Store: frontendSt},
	}

	report, err := search.CrossRepoContractBridges(stores, search.CrossRepoMatchOptions{})
	if err != nil {
		t.Fatalf("CrossRepoContractBridges: %v", err)
	}
	if len(report.UnmatchedConsumers) != 0 {
		t.Fatalf("expected 0 unmatched consumers, got %+v", report.UnmatchedConsumers)
	}
	if len(report.UnmatchedProviders) != 0 {
		t.Fatalf("expected 0 unmatched providers, got %+v", report.UnmatchedProviders)
	}
	foundUser := false
	foundRepo := false
	for _, b := range report.Bridges {
		if b.Provider.HandlerName == "getUser" && b.Consumer.Path == "/users/42" && b.MatchKind == "param" {
			foundUser = true
		}
		if b.Provider.HandlerName == "getRepo" && b.Consumer.Path == "/orgs/acme/repos/treedb" && b.MatchKind == "param" {
			foundRepo = true
		}
	}
	if !foundUser || !foundRepo {
		t.Fatalf("expected param bridges for /users/42 and /orgs/acme/repos/treedb, got %+v", report.Bridges)
	}

	// LookupContract for a concrete URL must also retrieve the parameterized provider and bridge.
	lookup, err := search.LookupContract(stores, "GET", "/users/42")
	if err != nil {
		t.Fatalf("LookupContract(GET /users/42): %v", err)
	}
	if len(lookup.Providers) != 1 || lookup.Providers[0].HandlerName != "getUser" {
		t.Fatalf("expected getUser provider for GET /users/42, got %+v", lookup.Providers)
	}
	if len(lookup.Bridges) != 1 || lookup.Bridges[0].MatchKind != "param" {
		t.Fatalf("expected 1 param bridge in LookupContract(GET /users/42), got %+v", lookup.Bridges)
	}

	// Parameterized subtree provider `GET /users/{id}/files/` must match concrete
	// descendant `/users/42/files/report` in both CrossRepoContractBridges and LookupContract.
	subtreeBackend := openContractSearchStore(t)
	subtreeFrontend := openContractSearchStore(t)
	if err := subtreeBackend.ReplaceFileContracts("files.go", ingestcontracts.ExtractHTTPFromSource("go", "files.go", []byte(`package api
import "net/http"
func mount(mux *http.ServeMux) {
	mux.HandleFunc("GET /users/{id}/files/", serveUserFiles)
}
`))); err != nil {
		t.Fatalf("store subtree backend: %v", err)
	}
	if err := subtreeFrontend.ReplaceFileContracts("files.ts", ingestcontracts.ExtractHTTPFromSource("typescript", "files.ts", []byte(`
export async function download() {
	await fetch('/users/42/files/report');
}
`))); err != nil {
		t.Fatalf("store subtree frontend: %v", err)
	}
	subStores := []search.RepoContractStore{
		{Repo: "acme/backend", Store: subtreeBackend},
		{Repo: "acme/frontend", Store: subtreeFrontend},
	}
	subReport, err := search.CrossRepoContractBridges(subStores, search.CrossRepoMatchOptions{})
	if err != nil {
		t.Fatalf("CrossRepoContractBridges subtree: %v", err)
	}
	if len(subReport.Bridges) != 1 || subReport.Bridges[0].Provider.HandlerName != "serveUserFiles" || subReport.Bridges[0].MatchKind != "subtree" {
		t.Fatalf("expected 1 parameterized subtree bridge, got %+v", subReport.Bridges)
	}
	subLookup, err := search.LookupContract(subStores, "GET", "/users/42/files/report")
	if err != nil {
		t.Fatalf("LookupContract(GET /users/42/files/report): %v", err)
	}
	if len(subLookup.Providers) != 1 || subLookup.Providers[0].HandlerName != "serveUserFiles" || len(subLookup.Bridges) != 1 {
		t.Fatalf("expected serveUserFiles provider and bridge in LookupContract, got providers=%+v bridges=%+v", subLookup.Providers, subLookup.Bridges)
	}

	// Embedded segment placeholder `app.get('/files/:name.json', serveJSON)` must
	// match concrete consumer `/files/report.json` in both CrossRepoContractBridges
	// and LookupContract.
	embBackend := openContractSearchStore(t)
	embFrontend := openContractSearchStore(t)
	if err := embBackend.ReplaceFileContracts("files.js", ingestcontracts.ExtractHTTPFromSource("javascript", "files.js", []byte(`
app.get('/files/:name.json', serveJSON);
`))); err != nil {
		t.Fatalf("store embedded backend: %v", err)
	}
	if err := embFrontend.ReplaceFileContracts("client.js", ingestcontracts.ExtractHTTPFromSource("javascript", "client.js", []byte(`
fetch('/files/report.json');
`))); err != nil {
		t.Fatalf("store embedded frontend: %v", err)
	}
	embStores := []search.RepoContractStore{
		{Repo: "acme/backend", Store: embBackend},
		{Repo: "acme/frontend", Store: embFrontend},
	}
	embReport, err := search.CrossRepoContractBridges(embStores, search.CrossRepoMatchOptions{})
	if err != nil {
		t.Fatalf("CrossRepoContractBridges embedded: %v", err)
	}
	if len(embReport.Bridges) != 1 || embReport.Bridges[0].Provider.HandlerName != "serveJSON" || embReport.Bridges[0].MatchKind != "param" {
		t.Fatalf("expected 1 embedded-param bridge for /files/report.json, got %+v", embReport.Bridges)
	}
	embLookup, err := search.LookupContract(embStores, "GET", "/files/report.json")
	if err != nil {
		t.Fatalf("LookupContract(GET /files/report.json): %v", err)
	}
	if len(embLookup.Providers) != 1 || embLookup.Providers[0].HandlerName != "serveJSON" || len(embLookup.Bridges) != 1 {
		t.Fatalf("expected serveJSON provider and bridge in LookupContract, got providers=%+v bridges=%+v", embLookup.Providers, embLookup.Bridges)
	}

	// Deep (>6-segment) consumer `/v1/orgs/acme/repos/repo/items/42` must still
	// match 3-parameter provider `/v1/orgs/:org/repos/:repo/items/:id`.
	deepBackend := openContractSearchStore(t)
	deepFrontend := openContractSearchStore(t)
	if err := deepBackend.ReplaceFileContracts("deep.go", ingestcontracts.ExtractHTTPFromSource("go", "deep.go", []byte(`package api
import "github.com/gin-gonic/gin"
func mount(r *gin.Engine) {
	r.GET("/v1/orgs/:org/repos/:repo/items/:id", getDeepItem)
}
`))); err != nil {
		t.Fatalf("store deep backend: %v", err)
	}
	if err := deepFrontend.ReplaceFileContracts("deep.ts", ingestcontracts.ExtractHTTPFromSource("typescript", "deep.ts", []byte(`
export async function load() {
	await fetch('/v1/orgs/acme/repos/repo/items/42');
}
`))); err != nil {
		t.Fatalf("store deep frontend: %v", err)
	}
	deepStores := []search.RepoContractStore{
		{Repo: "acme/backend", Store: deepBackend},
		{Repo: "acme/frontend", Store: deepFrontend},
	}
	deepReport, err := search.CrossRepoContractBridges(deepStores, search.CrossRepoMatchOptions{})
	if err != nil {
		t.Fatalf("CrossRepoContractBridges deep: %v", err)
	}
	if len(deepReport.Bridges) != 1 || deepReport.Bridges[0].Provider.HandlerName != "getDeepItem" {
		t.Fatalf("expected 1 deep multi-param bridge, got %+v", deepReport.Bridges)
	}
	deepLookup, err := search.LookupContract(deepStores, "GET", "/v1/orgs/acme/repos/repo/items/42")
	if err != nil {
		t.Fatalf("LookupContract deep: %v", err)
	}
	if len(deepLookup.Providers) != 1 || deepLookup.Providers[0].HandlerName != "getDeepItem" || len(deepLookup.Bridges) != 1 {
		t.Fatalf("expected getDeepItem in LookupContract deep, got providers=%+v bridges=%+v", deepLookup.Providers, deepLookup.Bridges)
	}

	// Multiple embedded-parameter segments `/files/:name.json/thumbs/:thumb.webp`
	// must match concrete `/files/a.json/thumbs/b.webp` in both bridges and lookup.
	multiEmbBackend := openContractSearchStore(t)
	multiEmbFrontend := openContractSearchStore(t)
	if err := multiEmbBackend.ReplaceFileContracts("thumbs.js", ingestcontracts.ExtractHTTPFromSource("javascript", "thumbs.js", []byte(`
app.get('/files/:name.json/thumbs/:thumb.webp', serveThumb);
`))); err != nil {
		t.Fatalf("store multi-embedded backend: %v", err)
	}
	if err := multiEmbFrontend.ReplaceFileContracts("thumbs_client.js", ingestcontracts.ExtractHTTPFromSource("javascript", "thumbs_client.js", []byte(`
fetch('/files/a.json/thumbs/b.webp');
`))); err != nil {
		t.Fatalf("store multi-embedded frontend: %v", err)
	}
	meStores := []search.RepoContractStore{
		{Repo: "acme/backend", Store: multiEmbBackend},
		{Repo: "acme/frontend", Store: multiEmbFrontend},
	}
	meReport, err := search.CrossRepoContractBridges(meStores, search.CrossRepoMatchOptions{})
	if err != nil {
		t.Fatalf("CrossRepoContractBridges multi-embedded: %v", err)
	}
	if len(meReport.Bridges) != 1 || meReport.Bridges[0].Provider.HandlerName != "serveThumb" {
		t.Fatalf("expected 1 multi-embedded bridge, got %+v", meReport.Bridges)
	}
	meLookup, err := search.LookupContract(meStores, "GET", "/files/a.json/thumbs/b.webp")
	if err != nil {
		t.Fatalf("LookupContract multi-embedded: %v", err)
	}
	if len(meLookup.Providers) != 1 || meLookup.Providers[0].HandlerName != "serveThumb" || len(meLookup.Bridges) != 1 {
		t.Fatalf("expected serveThumb in LookupContract multi-embedded, got providers=%+v bridges=%+v", meLookup.Providers, meLookup.Bridges)
	}

	// Non-punctuation embedded prefix `/api/v:version/users` matching `/api/v42/users`,
	// and deep 4-param subtree `GET /orgs/{org}/repos/{repo}/items/{item}/files/{path}/`
	// matching `/orgs/acme/repos/repo/items/42/files/docs/report`.
	resBackend := openContractSearchStore(t)
	resFrontend := openContractSearchStore(t)
	if err := resBackend.ReplaceFileContracts("v.js", ingestcontracts.ExtractHTTPFromSource("javascript", "v.js", []byte(`
app.get('/api/v:version/users', listVersionedUsers);
`))); err != nil {
		t.Fatalf("store embedded-prefix backend: %v", err)
	}
	if err := resBackend.ReplaceFileContracts("deep_sub.go", ingestcontracts.ExtractHTTPFromSource("go", "deep_sub.go", []byte(`package api
import "net/http"
func mount(mux *http.ServeMux) {
	mux.HandleFunc("GET /orgs/{org}/repos/{repo}/items/{item}/files/{path}/", serveDeepFiles)
}
`))); err != nil {
		t.Fatalf("store deep-subtree backend: %v", err)
	}
	if err := resFrontend.ReplaceFileContracts("client.ts", ingestcontracts.ExtractHTTPFromSource("typescript", "client.ts", []byte(`
fetch('/api/v42/users');
fetch('/orgs/acme/repos/repo/items/42/files/docs/report');
`))); err != nil {
		t.Fatalf("store residual frontend: %v", err)
	}
	resStores := []search.RepoContractStore{
		{Repo: "acme/backend", Store: resBackend},
		{Repo: "acme/frontend", Store: resFrontend},
	}
	resReport, err := search.CrossRepoContractBridges(resStores, search.CrossRepoMatchOptions{})
	if err != nil {
		t.Fatalf("CrossRepoContractBridges residual: %v", err)
	}
	foundV := false
	foundDeepSub := false
	for _, b := range resReport.Bridges {
		if b.Provider.HandlerName == "listVersionedUsers" && b.Consumer.Path == "/api/v42/users" {
			foundV = true
		}
		if b.Provider.HandlerName == "serveDeepFiles" && b.Consumer.Path == "/orgs/acme/repos/repo/items/42/files/docs/report" && b.MatchKind == "subtree" {
			foundDeepSub = true
		}
	}
	if !foundV || !foundDeepSub {
		t.Fatalf("expected residual bridges for /api/v42/users and deep 4-param subtree, got %+v", resReport.Bridges)
	}
	vLookup, err := search.LookupContract(resStores, "GET", "/api/v42/users")
	if err != nil || len(vLookup.Providers) != 1 || len(vLookup.Bridges) != 1 {
		t.Fatalf("expected LookupContract(/api/v42/users) match, err=%v providers=%+v bridges=%+v", err, vLookup.Providers, vLookup.Bridges)
	}
	dsLookup, err := search.LookupContract(resStores, "GET", "/orgs/acme/repos/repo/items/42/files/docs/report")
	if err != nil || len(dsLookup.Providers) != 1 || len(dsLookup.Bridges) != 1 {
		t.Fatalf("expected LookupContract(deep subtree) match, err=%v providers=%+v bridges=%+v", err, dsLookup.Providers, dsLookup.Bridges)
	}

	// Reverse lookup by provider's canonical parameterized/subtree ID must also
	// include matching concrete consumers and bridges.
	vParamLookup, err := search.LookupContract(resStores, "", "http::GET::/api/v{param}/users")
	if err != nil || len(vParamLookup.Providers) != 1 || len(vParamLookup.Consumers) != 1 || len(vParamLookup.Bridges) != 1 {
		t.Fatalf("expected LookupContract(http::GET::/api/v{param}/users) concrete consumer+bridge, err=%v providers=%+v consumers=%+v bridges=%+v",
			err, vParamLookup.Providers, vParamLookup.Consumers, vParamLookup.Bridges)
	}
	dsParamLookup, err := search.LookupContract(resStores, "GET", "/orgs/{param}/repos/{param}/items/{param}/files/{param}")
	if err != nil || len(dsParamLookup.Providers) != 1 || len(dsParamLookup.Consumers) != 1 || len(dsParamLookup.Bridges) != 1 {
		t.Fatalf("expected LookupContract(deep subtree canonical) concrete consumer+bridge, err=%v providers=%+v consumers=%+v bridges=%+v",
			err, dsParamLookup.Providers, dsParamLookup.Consumers, dsParamLookup.Bridges)
	}

	paramBackend := openContractSearchStore(t)
	paramFrontend := openContractSearchStore(t)
	if err := paramBackend.ReplaceFileContracts("users.go", ingestcontracts.ExtractHTTPFromSource("go", "users.go", []byte(`package api
func register(r *gin.Engine) {
	r.GET("/users/:id", getUser)
}
`))); err != nil {
		t.Fatalf("store param backend: %v", err)
	}
	if err := paramFrontend.ReplaceFileContracts("users.ts", ingestcontracts.ExtractHTTPFromSource("typescript", "users.ts", []byte(`
fetch('/users/42');
fetch('/users/42/posts');
`))); err != nil {
		t.Fatalf("store param frontend: %v", err)
	}
	paramStores := []search.RepoContractStore{
		{Repo: "acme/backend", Store: paramBackend},
		{Repo: "acme/frontend", Store: paramFrontend},
	}
	uLookup, err := search.LookupContract(paramStores, "", "http::GET::/users/{param}")
	if err != nil {
		t.Fatalf("LookupContract(http::GET::/users/{param}): %v", err)
	}
	if len(uLookup.Providers) != 1 || len(uLookup.Consumers) != 1 || len(uLookup.Bridges) != 1 {
		t.Fatalf("expected 1 provider, 1 concrete consumer (/users/42 only), 1 bridge; got providers=%+v consumers=%+v bridges=%+v",
			uLookup.Providers, uLookup.Consumers, uLookup.Bridges)
	}
	if uLookup.Consumers[0].Path != "/users/42" {
		t.Fatalf("expected consumer /users/42, got %+v", uLookup.Consumers)
	}

	// Flask GET routes implicitly serve HEAD requests in both CrossRepoContractBridges
	// and LookupContract.
	flaskBackend := openContractSearchStore(t)
	flaskClient := openContractSearchStore(t)
	if err := flaskBackend.ReplaceFileContracts("app.py", ingestcontracts.ExtractHTTPFromSource("python", "app.py", []byte(`
from flask import Flask
app = Flask(__name__)

@app.route('/health')
def health():
    return 'ok'

@app.route('/ready', methods=['GET'])
def ready():
    return 'ok'
`))); err != nil {
		t.Fatalf("store flask backend: %v", err)
	}
	if err := flaskClient.ReplaceFileContracts("probe.py", ingestcontracts.ExtractHTTPFromSource("python", "probe.py", []byte(`
import requests
requests.head('/health')
requests.head('/ready')
`))); err != nil {
		t.Fatalf("store flask client: %v", err)
	}
	flaskStores := []search.RepoContractStore{
		{Repo: "acme/flask-api", Store: flaskBackend},
		{Repo: "acme/probe", Store: flaskClient},
	}
	flaskReport, err := search.CrossRepoContractBridges(flaskStores, search.CrossRepoMatchOptions{Method: "HEAD"})
	if err != nil {
		t.Fatalf("CrossRepoContractBridges(Flask HEAD): %v", err)
	}
	if len(flaskReport.Bridges) != 2 {
		t.Fatalf("expected 2 Flask GET->HEAD bridges, got %+v", flaskReport.Bridges)
	}
	flaskLookup, err := search.LookupContract(flaskStores, "HEAD", "/health")
	if err != nil || len(flaskLookup.Providers) != 1 || len(flaskLookup.Consumers) != 1 || len(flaskLookup.Bridges) != 1 {
		t.Fatalf("expected LookupContract(HEAD /health) Flask bridge, err=%v providers=%+v consumers=%+v bridges=%+v",
			err, flaskLookup.Providers, flaskLookup.Consumers, flaskLookup.Bridges)
	}

	// LookupContract by canonical ContractID must preserve escaped percent sequences cleanly.
	pctStore := openContractSearchStore(t)
	pctContracts := ingestcontracts.ExtractHTTPFromSource("go", "pct.go", []byte(`package api
import "net/http"
func init() { http.HandleFunc("GET /files/%2520", servePct) }
`))
	if len(pctContracts) != 1 || pctContracts[0].ContractID != "http::GET::/files/%2520" {
		t.Fatalf("expected canonical ID http::GET::/files/%%2520, got %+v", pctContracts)
	}
	if err := pctStore.ReplaceFileContracts("pct.go", pctContracts); err != nil {
		t.Fatalf("store pct contracts: %v", err)
	}
	pctLookup, err := search.LookupContract([]search.RepoContractStore{{Repo: "acme/pct", Store: pctStore}}, "", pctContracts[0].ContractID)
	if err != nil || len(pctLookup.Providers) != 1 || pctLookup.Providers[0].Path != "/files/%2520" {
		t.Fatalf("expected LookupContract(%q) to find /files/%%2520, err=%v providers=%+v",
			pctContracts[0].ContractID, err, pctLookup.Providers)
	}

	// Fastify GET routes implicitly serve HEAD requests by default (exposeHeadRoutes: true).
	fastifyBackend := openContractSearchStore(t)
	fastifyClient := openContractSearchStore(t)
	if err := fastifyBackend.ReplaceFileContracts("server.js", ingestcontracts.ExtractHTTPFromSource("javascript", "server.js", []byte(`
fastify.get('/health', handleHealth);
`))); err != nil {
		t.Fatalf("store fastify backend: %v", err)
	}
	if err := fastifyClient.ReplaceFileContracts("probe.js", ingestcontracts.ExtractHTTPFromSource("javascript", "probe.js", []byte(`
fetch('/health', { method: 'HEAD' });
`))); err != nil {
		t.Fatalf("store fastify client: %v", err)
	}
	fastifyStores := []search.RepoContractStore{
		{Repo: "acme/fastify-api", Store: fastifyBackend},
		{Repo: "acme/probe", Store: fastifyClient},
	}
	fastifyReport, err := search.CrossRepoContractBridges(fastifyStores, search.CrossRepoMatchOptions{Method: "HEAD"})
	if err != nil || len(fastifyReport.Bridges) != 1 {
		t.Fatalf("expected 1 Fastify GET->HEAD bridge, err=%v bridges=%+v", err, fastifyReport.Bridges)
	}

	// Fastify route-level `exposeHeadRoute: false` opts out of implicit HEAD matching.
	fastifyOptOutBackend := openContractSearchStore(t)
	fastifyOptOutClient := openContractSearchStore(t)
	if err := fastifyOptOutBackend.ReplaceFileContracts("server.js", ingestcontracts.ExtractHTTPFromSource("javascript", "server.js", []byte(`
fastify.get('/users', { exposeHeadRoute: false }, listUsers);
`))); err != nil {
		t.Fatalf("store fastify opt-out backend: %v", err)
	}
	if err := fastifyOptOutClient.ReplaceFileContracts("probe.js", ingestcontracts.ExtractHTTPFromSource("javascript", "probe.js", []byte(`
fetch('/users', { method: 'HEAD' });
`))); err != nil {
		t.Fatalf("store fastify opt-out client: %v", err)
	}
	optOutStores := []search.RepoContractStore{
		{Repo: "acme/fastify-optout", Store: fastifyOptOutBackend},
		{Repo: "acme/probe", Store: fastifyOptOutClient},
	}
	optOutReport, err := search.CrossRepoContractBridges(optOutStores, search.CrossRepoMatchOptions{Method: "HEAD"})
	if err != nil || len(optOutReport.Bridges) != 0 {
		t.Fatalf("expected 0 bridges when exposeHeadRoute: false, err=%v bridges=%+v", err, optOutReport.Bridges)
	}

	// Concrete URL query in LookupContract preserves literal colons (https://svc/urn:uuid -> /urn:uuid).
	urnStore := openContractSearchStore(t)
	if err := urnStore.ReplaceFileContracts("urn.go", ingestcontracts.ExtractHTTPFromSource("go", "urn.go", []byte(`package api
import "net/http"
func init() {
	http.HandleFunc("GET /urn:uuid", handleUrn)
	http.Get("https://svc/urn:uuid")
}
`))); err != nil {
		t.Fatalf("store urn contracts: %v", err)
	}
	urnLookup, err := search.LookupContract([]search.RepoContractStore{{Repo: "acme/urn", Store: urnStore}}, "GET", "https://svc/urn:uuid")
	if err != nil || len(urnLookup.Providers) != 1 || len(urnLookup.Consumers) != 1 || len(urnLookup.Bridges) != 1 {
		t.Fatalf("expected LookupContract(GET https://svc/urn:uuid) to find provider+consumer+bridge, err=%v providers=%+v consumers=%+v bridges=%+v",
			err, urnLookup.Providers, urnLookup.Consumers, urnLookup.Bridges)
	}

	// Express routes accept optional trailing slashes by default, matching `fetch('/users/')`
	// in both CrossRepoContractBridges and LookupContract without collapsing slash-sensitive routes.
	expSlashBackend := openContractSearchStore(t)
	expSlashClient := openContractSearchStore(t)
	if err := expSlashBackend.ReplaceFileContracts("app.js", ingestcontracts.ExtractHTTPFromSource("javascript", "app.js", []byte(`
app.get('/users', listUsers);
`))); err != nil {
		t.Fatalf("store express backend: %v", err)
	}
	if err := expSlashClient.ReplaceFileContracts("client.js", ingestcontracts.ExtractHTTPFromSource("javascript", "client.js", []byte(`
fetch('/users/');
`))); err != nil {
		t.Fatalf("store express client: %v", err)
	}
	expSlashStores := []search.RepoContractStore{
		{Repo: "acme/express-api", Store: expSlashBackend},
		{Repo: "acme/web", Store: expSlashClient},
	}
	expSlashReport, err := search.CrossRepoContractBridges(expSlashStores, search.CrossRepoMatchOptions{})
	if err != nil || len(expSlashReport.Bridges) != 1 {
		t.Fatalf("expected 1 Express trailing-slash bridge, err=%v bridges=%+v", err, expSlashReport.Bridges)
	}
	expLookupSlash, err := search.LookupContract(expSlashStores, "GET", "https://svc/users/")
	if err != nil || len(expLookupSlash.Providers) != 1 || len(expLookupSlash.Consumers) != 1 || len(expLookupSlash.Bridges) != 1 {
		t.Fatalf("expected LookupContract(GET https://svc/users/) to match Express /users, err=%v p=%+v c=%+v b=%+v",
			err, expLookupSlash.Providers, expLookupSlash.Consumers, expLookupSlash.Bridges)
	}
	expLookupNoSlash, err := search.LookupContract(expSlashStores, "GET", "/users")
	if err != nil || len(expLookupNoSlash.Providers) != 1 || len(expLookupNoSlash.Consumers) != 1 || len(expLookupNoSlash.Bridges) != 1 {
		t.Fatalf("expected LookupContract(GET /users) to include Express trailing-slash consumer /users/, err=%v p=%+v c=%+v b=%+v",
			err, expLookupNoSlash.Providers, expLookupNoSlash.Consumers, expLookupNoSlash.Bridges)
	}

	// Relative-path LookupContract("/users/") preserves trailing slash for slash-sensitive Flask routes.
	flaskSlashStore := openContractSearchStore(t)
	if err := flaskSlashStore.ReplaceFileContracts("app.py", ingestcontracts.ExtractHTTPFromSource("python", "app.py", []byte(`
from flask import Flask
app = Flask(__name__)

@app.get('/users/')
def list_users():
    return []

requests.get('https://svc/users/')
`))); err != nil {
		t.Fatalf("store flask slash contracts: %v", err)
	}
	flaskSlashLookup, err := search.LookupContract([]search.RepoContractStore{{Repo: "acme/flask", Store: flaskSlashStore}}, "GET", "/users/")
	if err != nil || len(flaskSlashLookup.Providers) != 1 || len(flaskSlashLookup.Consumers) != 1 || len(flaskSlashLookup.Bridges) != 1 {
		t.Fatalf("expected LookupContract(GET /users/) to find Flask /users/ provider+consumer+bridge, err=%v p=%+v c=%+v b=%+v",
			err, flaskSlashLookup.Providers, flaskSlashLookup.Consumers, flaskSlashLookup.Bridges)
	}

	// ServeMux catch-all `POST /files/{path...}` requires a slash boundary:
	// POST `https://svc/files` must NOT bridge, while POST `https://svc/files/` DOES bridge.
	muxCatchBackend := openContractSearchStore(t)
	muxCatchClient := openContractSearchStore(t)
	if err := muxCatchBackend.ReplaceFileContracts("srv.go", ingestcontracts.ExtractHTTPFromSource("go", "srv.go", []byte(`package api
import "net/http"
func init() {
	http.HandleFunc("POST /files/{path...}", handleFiles)
}
`))); err != nil {
		t.Fatalf("store mux catch-all backend: %v", err)
	}
	if err := muxCatchClient.ReplaceFileContracts("cli.go", ingestcontracts.ExtractHTTPFromSource("go", "cli.go", []byte(`package cli
import "net/http"
func call() {
	http.Post("https://svc/files", "text/plain", nil)
	http.Post("https://svc/files/", "text/plain", nil)
}
`))); err != nil {
		t.Fatalf("store mux catch-all client: %v", err)
	}
	muxCatchStores := []search.RepoContractStore{
		{Repo: "acme/srv", Store: muxCatchBackend},
		{Repo: "acme/cli", Store: muxCatchClient},
	}
	muxCatchReport, err := search.CrossRepoContractBridges(muxCatchStores, search.CrossRepoMatchOptions{})
	if err != nil || len(muxCatchReport.Bridges) != 1 || muxCatchReport.Bridges[0].Consumer.Path != "/files/" {
		t.Fatalf("expected only POST /files/ (not unslashed POST /files) to bridge to POST /files/{path...}, err=%v bridges=%+v", err, muxCatchReport.Bridges)
	}

	// LookupContract detects URL schemes only at the start (query `next=https://...` stays a route pattern),
	// and slash-ending Express lookup `/users/` also retrieves non-slash consumers `fetch('/users')`.
	expQueryStore := openContractSearchStore(t)
	if err := expQueryStore.ReplaceFileContracts("app.js", ingestcontracts.ExtractHTTPFromSource("javascript", "app.js", []byte(`
app.get('/users/:id', getUser);
app.get('/users', listUsers);
fetch('/users/42');
fetch('/users');
`))); err != nil {
		t.Fatalf("store express query contracts: %v", err)
	}
	eqStores := []search.RepoContractStore{{Repo: "acme/exp", Store: expQueryStore}}
	qSchemeLookup, err := search.LookupContract(eqStores, "GET", "/users/:id?next=https://svc/home")
	if err != nil || len(qSchemeLookup.Providers) != 1 || len(qSchemeLookup.Consumers) != 1 || len(qSchemeLookup.Bridges) != 1 {
		t.Fatalf("expected /users/:id?next=https://svc/home to normalize as route pattern /users/{param}, err=%v p=%+v c=%+v b=%+v",
			err, qSchemeLookup.Providers, qSchemeLookup.Consumers, qSchemeLookup.Bridges)
	}
	slashToNoSlash, err := search.LookupContract(eqStores, "GET", "/users/")
	if err != nil || len(slashToNoSlash.Providers) != 1 || len(slashToNoSlash.Consumers) != 1 || len(slashToNoSlash.Bridges) != 1 {
		t.Fatalf("expected LookupContract(GET /users/) to retrieve non-slash consumer fetch('/users') for Express, err=%v p=%+v c=%+v b=%+v",
			err, slashToNoSlash.Providers, slashToNoSlash.Consumers, slashToNoSlash.Bridges)
	}

	// Fastify catch-all `fastify.get('/files/*', h)` enforces slash boundary:
	// `fetch('/files')` must NOT bridge, while `fetch('/files/a')` DOES bridge.
	fastifyCatchStore := openContractSearchStore(t)
	if err := fastifyCatchStore.ReplaceFileContracts("srv.js", ingestcontracts.ExtractHTTPFromSource("javascript", "srv.js", []byte(`
fastify.get('/files/*', handleFiles);
fetch('/files');
fetch('/files/a');
`))); err != nil {
		t.Fatalf("store fastify catch-all contracts: %v", err)
	}
	fcReport, err := search.CrossRepoContractBridges([]search.RepoContractStore{{Repo: "acme/fc", Store: fastifyCatchStore}}, search.CrossRepoMatchOptions{})
	if err != nil || len(fcReport.Bridges) != 1 || fcReport.Bridges[0].Consumer.Path != "/files/a" {
		t.Fatalf("expected only /files/a (not /files) to bridge to fastify.get('/files/*'), err=%v bridges=%+v", err, fcReport.Bridges)
	}

	// Default Express routes match case-insensitively (`app.get('/Users', h)` <-> `fetch('/users')`)
	// in both CrossRepoContractBridges and LookupContract without affecting case-sensitive frameworks.
	expCaseStore := openContractSearchStore(t)
	if err := expCaseStore.ReplaceFileContracts("case.js", ingestcontracts.ExtractHTTPFromSource("javascript", "case.js", []byte(`
app.get('/Users', listUsers);
fetch('/users');
`))); err != nil {
		t.Fatalf("store express case contracts: %v", err)
	}
	ecStores := []search.RepoContractStore{{Repo: "acme/ec", Store: expCaseStore}}
	ecReport, err := search.CrossRepoContractBridges(ecStores, search.CrossRepoMatchOptions{})
	if err != nil || len(ecReport.Bridges) != 1 {
		t.Fatalf("expected 1 case-insensitive Express bridge (/Users <-> /users), err=%v bridges=%+v", err, ecReport.Bridges)
	}
	ecLookup, err := search.LookupContract(ecStores, "GET", "/users")
	if err != nil || len(ecLookup.Providers) != 1 || len(ecLookup.Consumers) != 1 || len(ecLookup.Bridges) != 1 {
		t.Fatalf("expected LookupContract(GET /users) to find Express /Users provider+bridge, err=%v p=%+v c=%+v b=%+v",
			err, ecLookup.Providers, ecLookup.Consumers, ecLookup.Bridges)
	}

	// Lowercase Express parameterized provider (`app.get('/users/:id', h)`) matches
	// mixed-case consumer (`fetch('/Users/42')`) in CrossRepoContractBridges.
	expParamCaseStore := openContractSearchStore(t)
	if err := expParamCaseStore.ReplaceFileContracts("pcase.js", ingestcontracts.ExtractHTTPFromSource("javascript", "pcase.js", []byte(`
app.get('/users/:id', getUser);
fetch('/Users/42');
`))); err != nil {
		t.Fatalf("store express param case contracts: %v", err)
	}
	epcReport, err := search.CrossRepoContractBridges([]search.RepoContractStore{{Repo: "acme/epc", Store: expParamCaseStore}}, search.CrossRepoMatchOptions{})
	if err != nil || len(epcReport.Bridges) != 1 {
		t.Fatalf("expected 1 case-insensitive Express param bridge (/users/:id <-> /Users/42), err=%v bridges=%+v", err, epcReport.Bridges)
	}

	// Reverse LookupContract(GET /users) retrieves mixed-case consumers (`fetch('/USERS')`)
	// when a case-insensitive Express provider serves `/users`.
	expRevCaseStore := openContractSearchStore(t)
	if err := expRevCaseStore.ReplaceFileContracts("revcase.js", ingestcontracts.ExtractHTTPFromSource("javascript", "revcase.js", []byte(`
app.get('/users', listUsers);
fetch('/USERS');
`))); err != nil {
		t.Fatalf("store express revcase contracts: %v", err)
	}
	ercLookup, err := search.LookupContract([]search.RepoContractStore{{Repo: "acme/erc", Store: expRevCaseStore}}, "GET", "/users")
	if err != nil || len(ercLookup.Providers) != 1 || len(ercLookup.Consumers) != 1 || len(ercLookup.Bridges) != 1 {
		t.Fatalf("expected LookupContract(GET /users) to find mixed-case consumer /USERS + bridge, err=%v p=%+v c=%+v b=%+v",
			err, ercLookup.Providers, ercLookup.Consumers, ercLookup.Bridges)
	}

	// Explicit Express `caseSensitive: true` prevents bridging `/Users` to `/users`.
	expCaseSensStore := openContractSearchStore(t)
	if err := expCaseSensStore.ReplaceFileContracts("cs.js", ingestcontracts.ExtractHTTPFromSource("javascript", "cs.js", []byte(`
const router = express.Router({ caseSensitive: true });
router.get('/Users', listUsers);
fetch('/users');
`))); err != nil {
		t.Fatalf("store express caseSensitive contracts: %v", err)
	}
	ecsReport, err := search.CrossRepoContractBridges([]search.RepoContractStore{{Repo: "acme/ecs", Store: expCaseSensStore}}, search.CrossRepoMatchOptions{})
	if err != nil || len(ecsReport.Bridges) != 0 {
		t.Fatalf("expected 0 bridges for express.Router({ caseSensitive: true }) /Users vs /users, err=%v bridges=%+v", err, ecsReport.Bridges)
	}

	// NestJS GET providers implicitly serve HEAD requests (default Express adapter).
	nestHeadStore := openContractSearchStore(t)
	if err := nestHeadStore.ReplaceFileContracts("health.ts", ingestcontracts.ExtractHTTPFromSource("typescript", "health.ts", []byte(`
@Controller('/health')
class HealthController {
	@Get()
	status() {}
}
fetch('/health', { method: 'HEAD' });
`))); err != nil {
		t.Fatalf("store nestjs head contracts: %v", err)
	}
	nhReport, err := search.CrossRepoContractBridges([]search.RepoContractStore{{Repo: "acme/nest", Store: nestHeadStore}}, search.CrossRepoMatchOptions{Method: "HEAD"})
	if err != nil || len(nhReport.Bridges) != 1 {
		t.Fatalf("expected 1 NestJS GET->HEAD bridge, err=%v bridges=%+v", err, nhReport.Bridges)
	}

	// Stored Express `{ caseSensitive: true, strict: true }` retains both flags after
	// storage round-trip, rejecting `/USERS` and `/users/` while matching `/users`.
	expStrictStored := openContractSearchStore(t)
	if err := expStrictStored.ReplaceFileContracts("strict_stored.js", ingestcontracts.ExtractHTTPFromSource("javascript", "strict_stored.js", []byte(`
const router = express.Router({ caseSensitive: true, strict: true });
router.get('/users', listUsers);
fetch('/USERS');
fetch('/users/');
fetch('/users');
`))); err != nil {
		t.Fatalf("store express strict_stored contracts: %v", err)
	}
	essStores := []search.RepoContractStore{{Repo: "acme/ess", Store: expStrictStored}}
	essReport, err := search.CrossRepoContractBridges(essStores, search.CrossRepoMatchOptions{})
	if err != nil || len(essReport.Bridges) != 1 || essReport.Bridges[0].Consumer.Path != "/users" {
		t.Fatalf("expected only exact /users bridge for caseSensitive+strict Express router, err=%v bridges=%+v", err, essReport.Bridges)
	}
	essSlashLookup, err := search.LookupContract(essStores, "GET", "/users/")
	if err != nil || len(essSlashLookup.Providers) != 0 || len(essSlashLookup.Bridges) != 0 {
		t.Fatalf("expected LookupContract(GET /users/) to find 0 providers/bridges for strict Express router, err=%v p=%+v b=%+v",
			err, essSlashLookup.Providers, essSlashLookup.Bridges)
	}

	// Express `{ strict: true }` (case-insensitive, strict trailing slash) matches
	// `/USERS` but rejects `/USERS/` in both CrossRepoContractBridges and LookupContract.
	expStrictOnly := openContractSearchStore(t)
	if err := expStrictOnly.ReplaceFileContracts("strict_only.js", ingestcontracts.ExtractHTTPFromSource("javascript", "strict_only.js", []byte(`
const router = express.Router({ strict: true });
router.get('/users', listUsers);
fetch('/USERS/');
fetch('/USERS');
`))); err != nil {
		t.Fatalf("store express strict_only contracts: %v", err)
	}
	esoStores := []search.RepoContractStore{{Repo: "acme/eso", Store: expStrictOnly}}
	esoReport, err := search.CrossRepoContractBridges(esoStores, search.CrossRepoMatchOptions{})
	if err != nil || len(esoReport.Bridges) != 1 || esoReport.Bridges[0].Consumer.Path != "/USERS" {
		t.Fatalf("expected only /USERS (not /USERS/) to bridge for strict:true Express router, err=%v bridges=%+v", err, esoReport.Bridges)
	}
	esoSlashLookup, err := search.LookupContract(esoStores, "GET", "/USERS/")
	if err != nil || len(esoSlashLookup.Providers) != 0 || len(esoSlashLookup.Bridges) != 0 {
		t.Fatalf("expected LookupContract(GET /USERS/) to find 0 providers/bridges for strict:true Express router, err=%v p=%+v b=%+v",
			err, esoSlashLookup.Providers, esoSlashLookup.Bridges)
	}

	// Default Express catch-all providers match case-insensitively (`app.get('/Files/*', h)` <-> `fetch('/files/a')`,
	// and `app.get('/files/*', h)` <-> `fetch('/Files/a')`), while `caseSensitive: true` blocks cross-case matches.
	expCatchCase := openContractSearchStore(t)
	if err := expCatchCase.ReplaceFileContracts("catch_case.js", ingestcontracts.ExtractHTTPFromSource("javascript", "catch_case.js", []byte(`
app.get('/Files/*', serveFiles);
fetch('/files/a');
`))); err != nil {
		t.Fatalf("store express catch_case contracts: %v", err)
	}
	eccStores := []search.RepoContractStore{{Repo: "acme/ecc", Store: expCatchCase}}
	eccReport, err := search.CrossRepoContractBridges(eccStores, search.CrossRepoMatchOptions{})
	if err != nil || len(eccReport.Bridges) != 1 || eccReport.Bridges[0].MatchKind != "subtree" {
		t.Fatalf("expected 1 case-insensitive Express catch-all bridge (/Files/* <-> /files/a), err=%v bridges=%+v", err, eccReport.Bridges)
	}
	eccLookup, err := search.LookupContract(eccStores, "GET", "/files/a")
	if err != nil || len(eccLookup.Providers) != 1 || len(eccLookup.Bridges) != 1 {
		t.Fatalf("expected LookupContract(GET /files/a) to find /Files/* provider+bridge, err=%v p=%+v b=%+v",
			err, eccLookup.Providers, eccLookup.Bridges)
	}
	expCatchLower := openContractSearchStore(t)
	if err := expCatchLower.ReplaceFileContracts("catch_lower.js", ingestcontracts.ExtractHTTPFromSource("javascript", "catch_lower.js", []byte(`
app.get('/files/*', serveFiles);
fetch('/Files/a');
`))); err != nil {
		t.Fatalf("store express catch_lower contracts: %v", err)
	}
	eclStores := []search.RepoContractStore{{Repo: "acme/ecl", Store: expCatchLower}}
	eclReport, err := search.CrossRepoContractBridges(eclStores, search.CrossRepoMatchOptions{})
	if err != nil || len(eclReport.Bridges) != 1 || eclReport.Bridges[0].MatchKind != "subtree" {
		t.Fatalf("expected 1 case-insensitive Express catch-all bridge (/files/* <-> /Files/a), err=%v bridges=%+v", err, eclReport.Bridges)
	}
	expCatchCS := openContractSearchStore(t)
	if err := expCatchCS.ReplaceFileContracts("catch_cs.js", ingestcontracts.ExtractHTTPFromSource("javascript", "catch_cs.js", []byte(`
const router = express.Router({ caseSensitive: true });
router.get('/Files/*', serveFiles);
fetch('/files/a');
`))); err != nil {
		t.Fatalf("store express catch_cs contracts: %v", err)
	}
	eccsReport, err := search.CrossRepoContractBridges([]search.RepoContractStore{{Repo: "acme/eccs", Store: expCatchCS}}, search.CrossRepoMatchOptions{})
	if err != nil || len(eccsReport.Bridges) != 0 {
		t.Fatalf("expected 0 bridges for caseSensitive Express catch-all /Files/* vs /files/a, err=%v bridges=%+v", err, eccsReport.Bridges)
	}

	// Parameterized subtree provider (`mux.HandleFunc("GET /files/{id}/", h)`) requires
	// a slash boundary, so `LookupContract("GET", "https://svc/files/42")` must not return it.
	muxParamSubtree := openContractSearchStore(t)
	if err := muxParamSubtree.ReplaceFileContracts("srv.go", ingestcontracts.ExtractHTTPFromSource("go", "srv.go", []byte(`
package main
func register(mux *http.ServeMux) {
	mux.HandleFunc("GET /files/{id}/", serveFile)
}
`))); err != nil {
		t.Fatalf("store mux param subtree contracts: %v", err)
	}
	mpsLookup, err := search.LookupContract([]search.RepoContractStore{{Repo: "acme/mps", Store: muxParamSubtree}}, "GET", "https://svc/files/42")
	if err != nil || len(mpsLookup.Providers) != 0 {
		t.Fatalf("expected LookupContract(GET https://svc/files/42) to exclude parameterized subtree provider /files/{id}/, err=%v p=%+v",
			err, mpsLookup.Providers)
	}

	// Concrete LookupContract(GET /users/42) against Express parameterized provider
	// `app.get('/users/:id', h)` propagates reverse case-insensitive/trailing-slash flags
	// so `fetch('/USERS/42')` is returned in Consumers and Bridges.
	expParamRevStore := openContractSearchStore(t)
	if err := expParamRevStore.ReplaceFileContracts("param_rev.js", ingestcontracts.ExtractHTTPFromSource("javascript", "param_rev.js", []byte(`
app.get('/users/:id', getUser);
fetch('/USERS/42');
`))); err != nil {
		t.Fatalf("store express param_rev contracts: %v", err)
	}
	eprLookup, err := search.LookupContract([]search.RepoContractStore{{Repo: "acme/epr", Store: expParamRevStore}}, "GET", "/users/42")
	if err != nil || len(eprLookup.Providers) != 1 || len(eprLookup.Consumers) != 1 || len(eprLookup.Bridges) != 1 {
		t.Fatalf("expected LookupContract(GET /users/42) to find /users/:id provider + /USERS/42 consumer + bridge, err=%v p=%+v c=%+v b=%+v",
			err, eprLookup.Providers, eprLookup.Consumers, eprLookup.Bridges)
	}

	// Express matches routes against raw percent-encoded pathnames:
	// `app.get('/a%62', h)` must NOT bridge to `fetch('/ab')`, and literal
	// Unicode/space routes (`app.get('/café', h)`, `app.get('/a b', h)`) must NOT
	// bridge to percent-encoded wire consumers (`fetch('/caf%C3%A9')`, `fetch('/a%20b')`).
	expEncStore := openContractSearchStore(t)
	if err := expEncStore.ReplaceFileContracts("exp_enc.js", ingestcontracts.ExtractHTTPFromSource("javascript", "exp_enc.js", []byte(`
app.get('/a%62', h1);
app.get('/café', h2);
app.get('/a b', h3);
fetch('/ab');
fetch('/caf%C3%A9');
fetch('/a%20b');
`))); err != nil {
		t.Fatalf("store express encoded contracts: %v", err)
	}
	eeReport, err := search.CrossRepoContractBridges([]search.RepoContractStore{{Repo: "acme/ee", Store: expEncStore}}, search.CrossRepoMatchOptions{})
	if err != nil || len(eeReport.Bridges) != 0 {
		t.Fatalf("expected 0 bridges for Express raw-encoded path mismatches, err=%v bridges=%+v", err, eeReport.Bridges)
	}

	// Consumer wire path (`fetch('/a%62')`) bridges to `app.get('/a%62', h1)`
	// and NOT `app.get('/ab', h2)` in both CrossRepoContractBridges and LookupContract.
	expWireStore := openContractSearchStore(t)
	if err := expWireStore.ReplaceFileContracts("exp_wire.js", ingestcontracts.ExtractHTTPFromSource("javascript", "exp_wire.js", []byte(`
app.get('/a%62', h1);
app.get('/ab', h2);
fetch('/a%62');
`))); err != nil {
		t.Fatalf("store express wire contracts: %v", err)
	}
	ewStores := []search.RepoContractStore{{Repo: "acme/ew", Store: expWireStore}}
	ewReport, err := search.CrossRepoContractBridges(ewStores, search.CrossRepoMatchOptions{})
	if err != nil || len(ewReport.Bridges) != 1 || ewReport.Bridges[0].Provider.HandlerName != "h1" {
		t.Fatalf("expected fetch('/a%%62') to bridge only to h1 (/a%%62), err=%v bridges=%+v", err, ewReport.Bridges)
	}
	ewLookup, err := search.LookupContract(ewStores, "GET", "/a%62")
	if err != nil || len(ewLookup.Providers) != 1 || ewLookup.Providers[0].HandlerName != "h1" || len(ewLookup.Bridges) != 1 {
		t.Fatalf("expected LookupContract(GET /a%%62) to find only h1 + bridge, err=%v p=%+v b=%+v",
			err, ewLookup.Providers, ewLookup.Bridges)
	}

	// Fetch literal Unicode/space paths percent-encode WirePath so `fetch('/café')` and
	// `fetch('/a b')` bridge to Express `/caf%C3%A9` and `/a%20b` providers; parameterized
	// wire lookup `LookupContract(GET https://svc/a%62/42)` returns `/a%62/:id` (not `/ab/:id`).
	expWireEnc := openContractSearchStore(t)
	if err := expWireEnc.ReplaceFileContracts("exp_wire_enc.js", ingestcontracts.ExtractHTTPFromSource("javascript", "exp_wire_enc.js", []byte(`
app.get('/caf%C3%A9', serveCafe);
app.get('/a%20b', serveSpace);
app.get('/a%62/:id', serveEncodedParam);
app.get('/ab/:id', servePlainParam);
fetch('/café');
fetch('/a b');
`))); err != nil {
		t.Fatalf("store express wire_enc contracts: %v", err)
	}
	eweStores := []search.RepoContractStore{{Repo: "acme/ewe", Store: expWireEnc}}
	eweReport, err := search.CrossRepoContractBridges(eweStores, search.CrossRepoMatchOptions{})
	if err != nil || len(eweReport.Bridges) != 2 {
		t.Fatalf("expected 2 bridges (fetch('/café')->/caf%%C3%%A9 and fetch('/a b')->/a%%20b), err=%v bridges=%+v", err, eweReport.Bridges)
	}
	eweParamLookup, err := search.LookupContract(eweStores, "GET", "https://svc/a%62/42")
	if err != nil || len(eweParamLookup.Providers) != 1 || eweParamLookup.Providers[0].HandlerName != "serveEncodedParam" {
		t.Fatalf("expected LookupContract(GET https://svc/a%%62/42) to return only serveEncodedParam (/a%%62/:id), err=%v p=%+v",
			err, eweParamLookup.Providers)
	}
	// Canonical contract ID lookup `http::GET::/a%62` finds WirePath consumer `fetch('/a%62')` + bridge.
	ewCanonLookup, err := search.LookupContract(ewStores, "GET", "http::GET::/a%62")
	if err != nil || len(ewCanonLookup.Providers) != 1 || len(ewCanonLookup.Consumers) != 1 || len(ewCanonLookup.Bridges) != 1 {
		t.Fatalf("expected LookupContract(http::GET::/a%%62) to find provider + WirePath consumer + bridge, err=%v p=%+v c=%+v b=%+v",
			err, ewCanonLookup.Providers, ewCanonLookup.Consumers, ewCanonLookup.Bridges)
	}

	// Embedded-parameter Express route + different-case template consumer emits exactly 1 bridge (no residual duplicate).
	expEmbDedup := openContractSearchStore(t)
	if err := expEmbDedup.ReplaceFileContracts("emb_dedup.js", ingestcontracts.ExtractHTTPFromSource("javascript", "emb_dedup.js", []byte(
		"app.get('/api/v:version', handleVersion);\nfetch(`/API/v${version}`);\n",
	))); err != nil {
		t.Fatalf("store express emb_dedup contracts: %v", err)
	}
	eedReport, err := search.CrossRepoContractBridges([]search.RepoContractStore{{Repo: "acme/eed", Store: expEmbDedup}}, search.CrossRepoMatchOptions{})
	if err != nil || len(eedReport.Bridges) != 1 {
		t.Fatalf("expected exactly 1 bridge for embedded-param case-insensitive Express route (no residual duplicate), err=%v bridges=%+v", err, eedReport.Bridges)
	}

	// Case-folded parameterized LookupContract(GET /USERS/42) propagates trailing-slash
	// insensitivity so `fetch('/users/42/')` is returned in Consumers and Bridges.
	expFoldSlash := openContractSearchStore(t)
	if err := expFoldSlash.ReplaceFileContracts("fold_slash.js", ingestcontracts.ExtractHTTPFromSource("javascript", "fold_slash.js", []byte(`
app.get('/users/:id', getUser);
fetch('/users/42/');
`))); err != nil {
		t.Fatalf("store express fold_slash contracts: %v", err)
	}
	efsLookup, err := search.LookupContract([]search.RepoContractStore{{Repo: "acme/efs", Store: expFoldSlash}}, "GET", "/USERS/42")
	if err != nil || len(efsLookup.Providers) != 1 || len(efsLookup.Consumers) != 1 || len(efsLookup.Bridges) != 1 {
		t.Fatalf("expected LookupContract(GET /USERS/42) to find /users/:id provider + /users/42/ consumer + bridge, err=%v p=%+v c=%+v b=%+v",
			err, efsLookup.Providers, efsLookup.Consumers, efsLookup.Bridges)
	}

	// Flask catch-all `@app.route('/files/<path:rest>')` requires a non-empty remainder,
	// so `fetch('/files/')` must NOT bridge while `fetch('/files/a')` DOES bridge.
	flaskCatchStore := openContractSearchStore(t)
	if err := flaskCatchStore.ReplaceFileContracts("app.py", ingestcontracts.ExtractHTTPFromSource("python", "app.py", []byte(`
from flask import Flask
app = Flask(__name__)
@app.route('/files/<path:rest>')
def serve_files(rest):
    return rest
`))); err != nil {
		t.Fatalf("store flask catch-all provider: %v", err)
	}
	if err := flaskCatchStore.ReplaceFileContracts("client.js", ingestcontracts.ExtractHTTPFromSource("javascript", "client.js", []byte(`
fetch('/files/');
fetch('/files/a');
`))); err != nil {
		t.Fatalf("store flask catch-all consumers: %v", err)
	}
	fcStores := []search.RepoContractStore{{Repo: "acme/flaskcatch", Store: flaskCatchStore}}
	flcReport, err := search.CrossRepoContractBridges(fcStores, search.CrossRepoMatchOptions{})
	if err != nil || len(flcReport.Bridges) != 1 || flcReport.Bridges[0].Consumer.Path != "/files/a" {
		t.Fatalf("expected Flask /files/<path:rest> to bridge only /files/a (not /files/), err=%v bridges=%+v", err, flcReport.Bridges)
	}
	flcLookup, err := search.LookupContract(fcStores, "GET", "/files/")
	if err != nil || len(flcLookup.Providers) != 0 || len(flcLookup.Bridges) != 0 {
		t.Fatalf("expected LookupContract(GET /files/) to return 0 Flask catch-all providers/bridges, err=%v p=%+v b=%+v",
			err, flcLookup.Providers, flcLookup.Bridges)
	}

	// Root Flask catch-all `@app.route('/<path:rest>')` requires a non-empty remainder and does not match `/`.
	flaskRootCatch := openContractSearchStore(t)
	if err := flaskRootCatch.ReplaceFileContracts("app.py", ingestcontracts.ExtractHTTPFromSource("python", "app.py", []byte(`
from flask import Flask
app = Flask(__name__)
@app.route('/<path:rest>')
def serve_all(rest):
    return rest
`))); err != nil {
		t.Fatalf("store flask root catch-all: %v", err)
	}
	if err := flaskRootCatch.ReplaceFileContracts("client.js", ingestcontracts.ExtractHTTPFromSource("javascript", "client.js", []byte(`
fetch('/');
fetch('/a');
`))); err != nil {
		t.Fatalf("store flask root consumers: %v", err)
	}
	frcReport, err := search.CrossRepoContractBridges([]search.RepoContractStore{{Repo: "acme/frc", Store: flaskRootCatch}}, search.CrossRepoMatchOptions{})
	if err != nil || len(frcReport.Bridges) != 1 || frcReport.Bridges[0].Consumer.Path != "/a" {
		t.Fatalf("expected Flask /<path:rest> to bridge only /a (not /), err=%v bridges=%+v", err, frcReport.Bridges)
	}
}

func TestCodeGraphContracts_RefOverlay(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("api/old.go", `package api
import "net/http"
func Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/old", func(w http.ResponseWriter, r *http.Request) {})
}
`)
	writeFile("web/client.ts", `export async function load() { return fetch("/v1/old"); }
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Commit an unindexed change: delete api/old.go, add api/new.go (POST /v2/orders),
	// and update web/client.ts to call POST /v2/orders.
	if err := os.Remove(filepath.Join(repoDir, "api", "old.go")); err != nil {
		t.Fatal(err)
	}
	writeFile("api/new.go", `package api
import "net/http"
func Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v2/orders", func(w http.ResponseWriter, r *http.Request) {})
}
`)
	writeFile("web/client.ts", `export async function createOrder() { return fetch("/v2/orders", { method: "POST" }); }
`)
	runGitCommit(t, repoDir, "add", "-A")
	runGitCommit(t, repoDir, "commit", "-m", "head")
	headSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	eng := search.NewEngine(st)

	// 1. Full match at headSHA must reflect POST /v2/orders and drop deleted GET /v1/old.
	fullResp, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Mode: "contracts",
		Ref:  headSHA,
	})
	if err != nil {
		t.Fatalf("CodeGraph contracts full ref=%s: %v", headSHA, err)
	}
	if fullResp.Snapshot == nil || fullResp.Snapshot.VerifiedCommit != headSHA {
		t.Fatalf("expected Snapshot.VerifiedCommit=%s, got %+v", headSHA, fullResp.Snapshot)
	}
	if fullResp.Contracts == nil || len(fullResp.Contracts.Bridges) != 1 || fullResp.Contracts.Bridges[0].Path != "/v2/orders" {
		t.Fatalf("expected 1 bridge for /v2/orders at headSHA, got %+v", fullResp.Contracts)
	}

	// 2. LookupContract for new endpoint at headSHA finds provider + consumer + bridge.
	newLookup, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Mode:   "contracts",
		Symbol: "POST /v2/orders",
		Ref:    headSHA,
	})
	if err != nil {
		t.Fatalf("CodeGraph contracts lookup POST /v2/orders: %v", err)
	}
	if newLookup.ContractLookup == nil || len(newLookup.ContractLookup.Providers) != 1 || len(newLookup.ContractLookup.Consumers) != 1 {
		t.Fatalf("expected 1 provider and 1 consumer for POST /v2/orders at headSHA, got %+v", newLookup.ContractLookup)
	}

	// 3. LookupContract for deleted endpoint at headSHA returns 0 providers and 0 consumers.
	oldLookup, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Mode:   "contracts",
		Symbol: "GET /v1/old",
		Ref:    headSHA,
	})
	if err != nil {
		t.Fatalf("CodeGraph contracts lookup GET /v1/old: %v", err)
	}
	if oldLookup.ContractLookup == nil || len(oldLookup.ContractLookup.Providers) != 0 || len(oldLookup.ContractLookup.Consumers) != 0 {
		t.Fatalf("expected 0 providers/consumers for deleted GET /v1/old at headSHA, got %+v", oldLookup.ContractLookup)
	}
}
