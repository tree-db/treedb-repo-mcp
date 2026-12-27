package symbols

import "testing"

func TestExtractWithEdges_CppFirstClassFeatures(t *testing.T) {
	src := []byte(`#include "storage/engine.hpp"
using storage::Engine;

namespace storage {

class BaseStore {
public:
    void flush();
};

class WalStore : public BaseStore {
public:
    void commit() {
        this->flush();
        storage::Engine::open();
        auto w = new Helper();
        BaseStore::flush();
    }
};

}
`)
	syms, edges, err := ExtractWithEdges("cpp", "src/wal_store.cpp", src)
	if err != nil {
		t.Fatalf("ExtractWithEdges(cpp): %v", err)
	}
	if len(syms) == 0 {
		t.Fatal("expected non-empty C++ symbols")
	}

	hasEdge := func(kind, caller, callee, qual string) bool {
		for _, e := range edges {
			if e.Kind == kind && e.CallerQualifiedName == caller && e.CalleeName == callee &&
				(qual == "" || e.CalleeQualifiedName == qual) {
				return true
			}
		}
		return false
	}
	if !hasEdge("imports", "src/wal_store.cpp", "engine.hpp", "storage/engine.hpp") {
		t.Fatalf("missing #include import edge; edges=%+v", edges)
	}
	if !hasEdge("imports", "src/wal_store.cpp", "Engine", "storage::Engine") {
		t.Fatalf("missing using_declaration import edge; edges=%+v", edges)
	}
	if !hasEdge("calls", "storage::WalStore", "BaseStore", "BaseStore") {
		t.Fatalf("missing base_class_clause inheritance edge WalStore -> BaseStore; edges=%+v", edges)
	}
	if !hasEdge("calls", "storage::WalStore::commit", "flush", "storage::WalStore::flush") {
		t.Fatalf("missing this->flush() resolution; edges=%+v", edges)
	}
	if !hasEdge("calls", "storage::WalStore::commit", "open", "storage::Engine::open") {
		t.Fatalf("missing full qualified storage::Engine::open edge; edges=%+v", edges)
	}
	if !hasEdge("calls", "storage::WalStore::commit", "Helper", "Helper") {
		t.Fatalf("missing new Helper() edge; edges=%+v", edges)
	}
	// Verify templated qualifiers keep trailing method name instead of truncating at '<'.
	tplSrc := []byte(`void f() { std::vector<int>::push_back(); }`)
	_, tplEdges, err := ExtractWithEdges("cpp", "src/tpl.cpp", tplSrc)
	if err != nil {
		t.Fatalf("ExtractWithEdges(tpl): %v", err)
	}
	foundPushBack := false
	for _, e := range tplEdges {
		if e.Kind == "calls" && e.CalleeName == "push_back" {
			foundPushBack = true
		}
	}
	if !foundPushBack {
		t.Fatalf("expected std::vector<int>::push_back() -> push_back; edges=%+v", tplEdges)
	}
	if got := SymbolsVersionForLang("cpp", "a.cpp"); got != ccppSymbolsVersion {
		t.Fatalf("SymbolsVersionForLang(cpp) = %q, want %q", got, ccppSymbolsVersion)
	}
	if got := EdgesVersionForLang("c", "a.c"); got != ccppEdgesVersion {
		t.Fatalf("EdgesVersionForLang(c) = %q, want %q", got, ccppEdgesVersion)
	}
}
