package symbols

import (
	"strings"
	"testing"
)

func TestExtractWithEdges_RustFirstClassFeatures(t *testing.T) {
	src := []byte(`use crate::db::{Engine as DbEngine, open_pool as init_pool, self};
use crate::traits::Storage;
pub use crate::db::DbConfig;
mod wal;

#[derive(Debug, Clone, Serialize)]
#[repr(C)]
pub struct Store {
    engine: DbEngine,
}

#[inline]
pub(crate) fn internal_helper() -> usize {
    1
}

impl Storage for Store {
    fn flush(&self) -> Result<(), String> {
        self.sync_wal();
        let _ = Self::default_timeout();
        let _ = init_pool();
        let _ = DbEngine::open::<u64>();
        audit_trace!("flush");
        println!("ignored stdlib macro");
        Ok(())
    }
}

impl Store {
    pub fn default_timeout() -> u64 {
        30
    }

    fn sync_wal(&self) {}
}

pub fn scoped_a() {
    use crate::jobs::run_job as exec;
    exec();
}

pub fn scoped_b() {
    exec();
}
`)

	syms, edges, err := ExtractWithEdges("rust", "src/store/mod.rs", src)
	if err != nil {
		t.Fatalf("ExtractWithEdges(rust): %v", err)
	}

	byQual := make(map[string]Symbol, len(syms))
	for _, s := range syms {
		byQual[s.QualifiedName] = s
	}

	// 1. Attribute-preserving signatures & pub vs pub(crate) visibility.
	st, ok := byQual["Store"]
	if !ok {
		t.Fatalf("missing Store symbol; syms=%+v", syms)
	}
	if !st.IsExported || !strings.Contains(st.Sig, "#[derive(Debug, Clone, Serialize)]") || !strings.Contains(st.Sig, "#[repr(C)]") {
		t.Fatalf("expected full ordered attributes in Store.Sig, got %+v", st)
	}
	helper, ok := byQual["internal_helper"]
	if !ok {
		t.Fatalf("missing internal_helper")
	}
	if helper.IsExported {
		t.Fatalf("expected pub(crate) internal_helper to have IsExported=false")
	}
	if !strings.Contains(helper.Sig, "#[inline]") {
		t.Fatalf("expected #[inline] in internal_helper Sig, got %q", helper.Sig)
	}
	flushMethod, ok := byQual["Store::flush"]
	if !ok || flushMethod.Kind != "method" || !flushMethod.IsExported {
		t.Fatalf("expected trait impl method Store::flush to be exported method, got %+v", flushMethod)
	}

	hasEdge := func(kind, callerQual, calleeName, calleeQual string) bool {
		for _, e := range edges {
			if e.Kind == kind && e.CallerQualifiedName == callerQual && e.CalleeName == calleeName &&
				(calleeQual == "" || e.CalleeQualifiedName == calleeQual) {
				return true
			}
		}
		return false
	}

	// 2. Flattened `use` trees, `pub use` re-export, and `mod wal;`.
	if !hasEdge("imports", "src/store/mod.rs", "Engine", "crate::db::Engine") {
		t.Fatalf("missing flattened import crate::db::Engine; edges=%+v", edges)
	}
	if !hasEdge("imports", "src/store/mod.rs", "open_pool", "crate::db::open_pool") {
		t.Fatalf("missing flattened import crate::db::open_pool; edges=%+v", edges)
	}
	if !hasEdge("imports", "src/store/mod.rs", "db", "crate::db") {
		t.Fatalf("missing self import crate::db; edges=%+v", edges)
	}
	if !hasEdge("imports", "src/store/mod.rs", "wal", "src/store/wal") {
		t.Fatalf("missing external mod wal import; edges=%+v", edges)
	}
	if !hasEdge("calls", "src/store/mod.rs", "DbConfig", "crate::db::DbConfig") {
		t.Fatalf("missing pub use re-export edge for DbConfig; edges=%+v", edges)
	}

	// 3. impl Trait for Type, custom derive, self., Self::, aliased fn, receiver-compatible type::fn, custom macro.
	wantCalls := []struct {
		caller string
		name   string
		qual   string
	}{
		{"Store", "Storage", "crate::traits::Storage"},
		{"Store", "Serialize", "Serialize"},
		{"Store::flush", "sync_wal", "Store::sync_wal"},
		{"Store::flush", "default_timeout", "Store::default_timeout"},
		{"Store::flush", "open_pool", "crate::db::open_pool"},
		{"Store::flush", "open", "Engine::open"},
		{"Store::flush", "audit_trace", "audit_trace"},
		{"scoped_a", "run_job", "crate::jobs::run_job"},
		{"scoped_b", "exec", "exec"},
	}
	for _, w := range wantCalls {
		if !hasEdge("calls", w.caller, w.name, w.qual) {
			t.Errorf("missing expected Rust call edge %s -> %s (%s); edges=%+v", w.caller, w.name, w.qual, edges)
		}
	}

	// 4. Negative checks: stdlib macros/derives/Ok and no lexical leak into scoped_b.
	for _, forbidden := range []string{"println", "Debug", "Clone", "Ok"} {
		for _, e := range edges {
			if e.Kind == "calls" && e.CalleeName == forbidden {
				t.Errorf("unexpected noise call edge for %q: %+v", forbidden, e)
			}
		}
	}
	if hasEdge("calls", "scoped_b", "run_job", "") {
		t.Fatalf("function-local use alias leaked from scoped_a into scoped_b; edges=%+v", edges)
	}

	// 5. Per-language backfill version checks.
	if got := SymbolsVersionForLang("rust", "src/lib.rs"); got != rustSymbolsVersion {
		t.Fatalf("SymbolsVersionForLang(rust) = %q, want %q", got, rustSymbolsVersion)
	}
	if got := EdgesVersionForLang("rust", "src/lib.rs"); got != rustEdgesVersion {
		t.Fatalf("EdgesVersionForLang(rust) = %q, want %q", got, rustEdgesVersion)
	}
}

func TestExtractWithEdges_RustFieldDelegationModuleIsolationAndImplAttrs(t *testing.T) {
	src := []byte(`use crate::outer::foo as shadowed_fn;
use crate::db::storage;

pub struct Service {
    wal: Wal,
}

#[async_trait]
impl Service {
    pub fn commit(&self) {
        self.wal.flush();
        let _ = crate::db::Engine::open();
        let _ = storage::Engine::open();
    }
}

mod inner {
    use crate::inner_traits::Runner as LocalRunner;

    pub struct Worker;

    impl LocalRunner for Worker {
        fn run(&self) {
            shadowed_fn();
        }
    }

    fn shadowed_fn() {}
}
`)
	_, edges, err := ExtractWithEdges("rust", "src/svc.rs", src)
	if err != nil {
		t.Fatalf("ExtractWithEdges(rust): %v", err)
	}
	hasCall := func(caller, callee, qual string) bool {
		for _, e := range edges {
			if e.Kind == "calls" && e.CallerQualifiedName == caller && e.CalleeName == callee && (qual == "" || e.CalleeQualifiedName == qual) {
				return true
			}
		}
		return false
	}
	// 1. Delegated field call self.wal.flush() must NOT be rewritten to Service::wal.flush.
	if !hasCall("Service::commit", "flush", "self.wal.flush") {
		t.Fatalf("expected delegated field call self.wal.flush untouched; edges=%+v", edges)
	}
	// 2. Module-qualified Engine::open() calls must normalize to receiver-compatible Engine::open.
	if !hasCall("Service::commit", "open", "Engine::open") {
		t.Fatalf("expected module-qualified Engine::open normalized to Engine::open; edges=%+v", edges)
	}
	// 3. #[async_trait] on impl Service attributes to Service, not file.
	if !hasCall("Service", "async_trait", "async_trait") {
		t.Fatalf("expected #[async_trait] on impl Service attributed to Service; edges=%+v", edges)
	}
	// 4. Inline mod must NOT inherit outer `use crate::outer::foo as shadowed_fn`,
	//    and impl LocalRunner for Worker must resolve LocalRunner from inner's `use`.
	if hasCall("inner::Worker::run", "foo", "") {
		t.Fatalf("outer use alias leaked into inline mod inner; edges=%+v", edges)
	}
	if !hasCall("inner::Worker::run", "shadowed_fn", "shadowed_fn") {
		t.Fatalf("expected inner::Worker::run -> shadowed_fn unaliased; edges=%+v", edges)
	}
	if !hasCall("inner::Worker", "Runner", "crate::inner_traits::Runner") {
		t.Fatalf("expected inline mod impl trait edge inner::Worker -> Runner; edges=%+v", edges)
	}

	// 5. Parameter and local `let` shadowing must mask outer `use` aliases.
	shadowSrc := []byte(`use crate::jobs::run as exec;

pub fn invoke_param(exec: fn()) {
    exec();
}

pub fn invoke_let() {
    let exec = || {};
    exec();
}

pub fn invoke_imported() {
    exec();
}
`)
	_, shadowEdges, err := ExtractWithEdges("rust", "src/shadow.rs", shadowSrc)
	if err != nil {
		t.Fatalf("ExtractWithEdges(shadow): %v", err)
	}
	hasShadow := func(caller, callee, qual string) bool {
		for _, e := range shadowEdges {
			if e.Kind == "calls" && e.CallerQualifiedName == caller && e.CalleeName == callee && (qual == "" || e.CalleeQualifiedName == qual) {
				return true
			}
		}
		return false
	}
	if hasShadow("invoke_param", "run", "") {
		t.Fatalf("parameter exec must shadow outer use alias run; edges=%+v", shadowEdges)
	}
	if hasShadow("invoke_let", "run", "") {
		t.Fatalf("local let exec must shadow outer use alias run; edges=%+v", shadowEdges)
	}
	if !hasShadow("invoke_imported", "run", "crate::jobs::run") {
		t.Fatalf("unshadowed invoke_imported must resolve to crate::jobs::run; edges=%+v", shadowEdges)
	}
}
