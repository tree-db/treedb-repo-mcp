package symbols

import (
	"strings"
	"testing"
)

func TestExtractPythonWithEdges_SymbolsDecoratorsDundersTypesConsts(t *testing.T) {
	src := `from typing import TypeAlias, TypeVar, NewType

DEFAULT_TIMEOUT = 30
_INTERNAL_FLAG = True
UserID = NewType("UserID", int)
RowAlias: TypeAlias = dict[str, int]
type Matrix[T] = list[list[T]]

@dataclass(frozen=True)
class SmtpConfig(BaseConfig):
    host: str = "localhost"

    def __init__(self, host: str) -> None:
        self.host = host

    def __call__(self) -> str:
        return self.host

    def _private_helper(self) -> None:
        pass

    def __mangled(self) -> None:
        pass

    @classmethod
    async def from_env(cls) -> "SmtpConfig":
        return cls("env")
`

	syms, _, err := ExtractWithEdges("python", "pkg/smtp/config.py", []byte(src))
	if err != nil {
		t.Fatalf("ExtractWithEdges: %v", err)
	}

	byQual := make(map[string]Symbol, len(syms))
	for _, s := range syms {
		byQual[s.QualifiedName] = s
	}

	assertSym := func(qual, wantKind string, wantExported bool, sigSubstr string) {
		t.Helper()
		s, ok := byQual[qual]
		if !ok {
			t.Fatalf("missing symbol %q; got %+v", qual, syms)
		}
		if s.Kind != wantKind {
			t.Errorf("symbol %q kind = %q, want %q", qual, s.Kind, wantKind)
		}
		if s.IsExported != wantExported {
			t.Errorf("symbol %q exported = %v, want %v", qual, s.IsExported, wantExported)
		}
		if sigSubstr != "" && !strings.Contains(s.Sig, sigSubstr) {
			t.Errorf("symbol %q sig = %q, want substring %q", qual, s.Sig, sigSubstr)
		}
	}

	assertSym("DEFAULT_TIMEOUT", "const", true, "DEFAULT_TIMEOUT = 30")
	assertSym("_INTERNAL_FLAG", "const", false, "_INTERNAL_FLAG = True")
	assertSym("UserID", "type", true, "NewType")
	assertSym("RowAlias", "type", true, "TypeAlias")
	assertSym("Matrix", "type", true, "type Matrix")
	assertSym("SmtpConfig", "class", true, "@dataclass(frozen=True) class SmtpConfig(BaseConfig)")
	assertSym("SmtpConfig.__init__", "method", true, "def __init__")
	assertSym("SmtpConfig.__call__", "method", true, "def __call__")
	assertSym("SmtpConfig._private_helper", "method", false, "def _private_helper")
	assertSym("SmtpConfig.__mangled", "method", false, "def __mangled")
	assertSym("SmtpConfig.from_env", "method", true, "@classmethod async def from_env")
}

func TestExtractPythonWithEdges_ImportsAliasesRelativeSelfSuperAndValueRefs(t *testing.T) {
	src := `import os, json as js
import pkg.db.jobs as jdb
from .hooks import BaseCoordinator, acquire_v3_lock
from ..utils.email import (
    send_email as dispatch_email,
    format_body,
)

@register_component
@app.route("/sync")
class VizioCoordinator(BaseCoordinator[dict], Generic[T]):
    default_loader = build_loader

    @cached_property
    def is_ready(self) -> bool:
        return self._check_ready()

    @classmethod
    def create(cls):
        return cls._from_defaults()

    async def _async_update_data(self):
        base_data = await super()._async_update_data()
        dispatch_email(format_body(base_data))
        jdb.fail_batches_for_job_sync(len(base_data))
        return workflow.execute_activity(
            acquire_v3_lock,
            retry_policy=RetryPolicy,
            default_factory=make_fallback,
        )

def make_fallback():
    return js.dumps({})

ACTIVITIES = [acquire_v3_lock, make_fallback]
HANDLERS = {"default": dispatch_email}
`

	_, edges, err := ExtractWithEdges("python", "products/warehouse/vizio/coordinator.py", []byte(src))
	if err != nil {
		t.Fatalf("ExtractWithEdges: %v", err)
	}

	hasEdge := func(callerQual, calleeName, calleeQual, kind string) bool {
		for _, e := range edges {
			if e.CallerQualifiedName == callerQual &&
				e.CalleeName == calleeName &&
				e.CalleeQualifiedName == calleeQual &&
				e.Kind == kind {
				return true
			}
		}
		return false
	}

	// 1. Multi-import & aliased import edges (no broken "os, json as js" strings)
	if !hasEdge("products/warehouse/vizio/coordinator.py", "os", "os", "imports") {
		t.Fatalf("missing clean import edge for os; got %+v", edges)
	}
	if !hasEdge("products/warehouse/vizio/coordinator.py", "js", "json", "imports") {
		t.Fatalf("missing aliased import edge for json as js; got %+v", edges)
	}
	if !hasEdge("products/warehouse/vizio/coordinator.py", "jdb", "pkg.db.jobs", "imports") {
		t.Fatalf("missing aliased import edge for pkg.db.jobs as jdb; got %+v", edges)
	}
	// 2. Relative imports resolved against repo-relative package path
	if !hasEdge("products/warehouse/vizio/coordinator.py", "hooks", "products.warehouse.vizio.hooks", "imports") {
		t.Fatalf("missing resolved relative import edge for .hooks; got %+v", edges)
	}
	if !hasEdge("products/warehouse/vizio/coordinator.py", "email", "products.warehouse.utils.email", "imports") {
		t.Fatalf("missing resolved relative import edge for ..utils.email; got %+v", edges)
	}

	// 3. Bare & parenthesized decorators attributed to decorated class/method
	if !hasEdge("VizioCoordinator", "register_component", "register_component", "calls") {
		t.Fatalf("missing bare decorator edge VizioCoordinator -> register_component; got %+v", edges)
	}
	if !hasEdge("VizioCoordinator", "route", "app.route", "calls") {
		t.Fatalf("missing parenthesized decorator edge VizioCoordinator -> app.route; got %+v", edges)
	}
	if !hasEdge("VizioCoordinator.is_ready", "cached_property", "cached_property", "calls") {
		t.Fatalf("missing method bare decorator edge VizioCoordinator.is_ready -> cached_property; got %+v", edges)
	}

	// 4. Superclass inheritance edge (unwrapping Generic subscript and skipping Generic noise)
	if !hasEdge("VizioCoordinator", "BaseCoordinator", "products.warehouse.vizio.hooks.BaseCoordinator", "calls") {
		t.Fatalf("missing inheritance edge VizioCoordinator -> BaseCoordinator; got %+v", edges)
	}
	for _, e := range edges {
		if e.CalleeName == "Generic" || e.CalleeName == "len" {
			t.Fatalf("unexpected builtin/typing noise edge: %+v", e)
		}
	}

	// 5. self.method, cls.method, super().method resolution
	if !hasEdge("VizioCoordinator.is_ready", "_check_ready", "VizioCoordinator._check_ready", "calls") {
		t.Fatalf("missing resolved self._check_ready edge; got %+v", edges)
	}
	if !hasEdge("VizioCoordinator.create", "_from_defaults", "VizioCoordinator._from_defaults", "calls") {
		t.Fatalf("missing resolved cls._from_defaults edge; got %+v", edges)
	}
	if !hasEdge("VizioCoordinator._async_update_data", "_async_update_data", "BaseCoordinator._async_update_data", "calls") {
		t.Fatalf("missing resolved super()._async_update_data -> BaseCoordinator._async_update_data edge; got %+v", edges)
	}

	// 6. Aliased function & module calls resolved to canonical targets
	if !hasEdge("VizioCoordinator._async_update_data", "send_email", "products.warehouse.utils.email.send_email", "calls") {
		t.Fatalf("missing aliased function call dispatch_email -> send_email; got %+v", edges)
	}
	if !hasEdge("VizioCoordinator._async_update_data", "fail_batches_for_job_sync", "pkg.db.jobs.fail_batches_for_job_sync", "calls") {
		t.Fatalf("missing aliased module call jdb.fail_batches_for_job_sync -> pkg.db.jobs.fail_batches_for_job_sync; got %+v", edges)
	}
	if !hasEdge("make_fallback", "dumps", "json.dumps", "calls") {
		t.Fatalf("missing aliased stdlib call js.dumps -> json.dumps; got %+v", edges)
	}

	// 7. Callable & class value references in call args, kwargs, and module registries
	if !hasEdge("VizioCoordinator._async_update_data", "acquire_v3_lock", "products.warehouse.vizio.hooks.acquire_v3_lock", "calls") {
		t.Fatalf("missing Temporal-style callable arg edge acquire_v3_lock; got %+v", edges)
	}
	if !hasEdge("VizioCoordinator._async_update_data", "RetryPolicy", "RetryPolicy", "calls") {
		t.Fatalf("missing PascalCase kwarg value-ref edge RetryPolicy; got %+v", edges)
	}
	if !hasEdge("VizioCoordinator._async_update_data", "make_fallback", "make_fallback", "calls") {
		t.Fatalf("missing same-file callable kwarg edge make_fallback; got %+v", edges)
	}
	if !hasEdge("products/warehouse/vizio/coordinator.py", "acquire_v3_lock", "products.warehouse.vizio.hooks.acquire_v3_lock", "calls") {
		t.Fatalf("missing module list registry value-ref edge acquire_v3_lock; got %+v", edges)
	}
	if !hasEdge("products/warehouse/vizio/coordinator.py", "send_email", "products.warehouse.utils.email.send_email", "calls") {
		t.Fatalf("missing module dict registry value-ref edge dispatch_email -> send_email; got %+v", edges)
	}
}

func TestExtractPythonWithEdges_PyiStubAndVersionForLang(t *testing.T) {
	if !SupportedLang("", "stubs/service.pyi") {
		t.Fatal("expected .pyi stub files to be supported by symbols extractor")
	}
	if got := SymbolsVersionForLang("python", "a.py"); got == SymbolsVersion {
		t.Fatalf("expected dedicated Python SymbolsVersionForLang, got default %q", got)
	}
	if got := EdgesVersionForLang("python", "a.py"); got == EdgesVersion {
		t.Fatalf("expected dedicated Python EdgesVersionForLang, got default %q", got)
	}
	if got := SymbolsVersionForLang("go", "a.go"); got != SymbolsVersion {
		t.Fatalf("expected Go SymbolsVersionForLang == %q, got %q", SymbolsVersion, got)
	}

	stub := `class Client:
    def fetch(self, url: str) -> bytes: ...
`
	syms, _, err := ExtractWithEdges("", "stubs/client.pyi", []byte(stub))
	if err != nil {
		t.Fatalf("ExtractWithEdges(.pyi): %v", err)
	}
	found := false
	for _, s := range syms {
		if s.QualifiedName == "Client.fetch" && s.Kind == "method" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected Client.fetch symbol from .pyi stub; got %+v", syms)
	}
}

func TestExtractPythonWithEdges_DottedImportsScopedLocalImportsDynamicBasesAndBuiltinShadow(t *testing.T) {
	src := `import pkg.jobs

def open(path):
    return path

def target():
    return 1

def caller():
    pkg.jobs.run()
    return target()

def boot():
    return open("x")

def other():
    from otherpkg import unrelated as target
    return target()

class DynamicDerived(make_base()):
    pass
`
	_, edges, err := ExtractWithEdges("python", "app/edge_cases.py", []byte(src))
	if err != nil {
		t.Fatalf("ExtractWithEdges: %v", err)
	}

	hasEdge := func(callerQual, calleeName, calleeQual, kind string) bool {
		for _, e := range edges {
			if e.CallerQualifiedName == callerQual &&
				e.CalleeName == calleeName &&
				e.CalleeQualifiedName == calleeQual &&
				e.Kind == kind {
				return true
			}
		}
		return false
	}

	// 1. Unaliased dotted import preserves pkg.jobs.run (NOT pkg.jobs.jobs.run).
	if !hasEdge("caller", "run", "pkg.jobs.run", "calls") {
		t.Fatalf("expected caller -> pkg.jobs.run for unaliased dotted import; got %+v", edges)
	}
	// 2. Function-local import in other() must NOT hijack sibling caller() -> target().
	if !hasEdge("caller", "target", "target", "calls") {
		t.Fatalf("expected caller -> target (unaffected by local import in other); got %+v", edges)
	}
	if !hasEdge("other", "unrelated", "otherpkg.unrelated", "calls") {
		t.Fatalf("expected other -> otherpkg.unrelated via function-local import; got %+v", edges)
	}
	// 3. Same-file def open() must not be filtered as builtin noise.
	if !hasEdge("boot", "open", "open", "calls") {
		t.Fatalf("expected boot -> open preserved when open is defined in module; got %+v", edges)
	}
	// 4. Dynamic superclass call class DynamicDerived(make_base()) must emit edge.
	if !hasEdge("DynamicDerived", "make_base", "make_base", "calls") {
		t.Fatalf("expected DynamicDerived -> make_base superclass call edge; got %+v", edges)
	}
}

func TestExtractPythonWithEdges_ClassImportScopeDefaultArgScopeAndMultilineDecorators(t *testing.T) {
	src := `from defaults import build, process

class ShadowBox:
    from override import reset as process
    class_attr = process()

    def method(self):
        return process()

def module_wrapper():
    return process()

def with_default(x=build()):
    from runtime import build
    return build(x)

@dec1
@dec2
@dec3
@dec4(
    mode="strict",
)
def multi_decorated():
    return 1
`
	syms, edges, err := ExtractWithEdges("python", "app/scoping.py", []byte(src))
	if err != nil {
		t.Fatalf("ExtractWithEdges: %v", err)
	}

	hasEdge := func(callerQual, calleeName, calleeQual string) bool {
		for _, e := range edges {
			if e.Kind == "calls" &&
				e.CallerQualifiedName == callerQual &&
				e.CalleeName == calleeName &&
				e.CalleeQualifiedName == calleeQual {
				return true
			}
		}
		return false
	}

	// 1. Class-body import applies to class-body exprs only; never leaks to module_wrapper or methods.
	if !hasEdge("ShadowBox", "reset", "override.reset") {
		t.Fatalf("expected ShadowBox class-body attr to resolve process -> override.reset; got %+v", edges)
	}
	if !hasEdge("ShadowBox.method", "process", "defaults.process") {
		t.Fatalf("expected ShadowBox.method to see enclosing defaults.process (not class-body import); got %+v", edges)
	}
	if !hasEdge("module_wrapper", "process", "defaults.process") {
		t.Fatalf("expected module_wrapper to see defaults.process (not leaked class-body import); got %+v", edges)
	}

	// 2. Function default argument evaluates in enclosing scope; body sees body-local import.
	if !hasEdge("with_default", "build", "defaults.build") {
		t.Fatalf("expected default arg build() to resolve to defaults.build; got %+v", edges)
	}
	if !hasEdge("with_default", "build", "runtime.build") {
		t.Fatalf("expected body call build(x) to resolve to runtime.build; got %+v", edges)
	}

	// 3. 4th decorator and continuation-line argument must be preserved in Sig.
	foundMulti := false
	for _, s := range syms {
		if s.QualifiedName == "multi_decorated" {
			foundMulti = true
			if !strings.Contains(s.Sig, "@dec4") || !strings.Contains(s.Sig, `mode="strict"`) {
				t.Fatalf("expected 4th decorator and continuation-line arg in Sig, got %q", s.Sig)
			}
		}
	}
	if !foundMulti {
		t.Fatalf("missing multi_decorated symbol; got %+v", syms)
	}
}
