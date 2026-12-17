package symbols

import (
	"strings"
	"testing"
)

func findSym(t *testing.T, syms []Symbol, name string) Symbol {
	t.Helper()
	for _, s := range syms {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("symbol %q not found in %+v", name, syms)
	return Symbol{}
}

func TestExtractGoInvalidSourcePosition(t *testing.T) {
	for _, src := range []string{"package example\n// before \xff\n", "not a package"} {
		syms, edges, err := ExtractWithEdges("go", "invalid.go", []byte(src))
		if err == nil || len(syms) != 0 || len(edges) != 0 {
			t.Fatalf("invalid input %q: symbols=%v edges=%v err=%v", src, syms, edges, err)
		}
	}
}

func TestExtract_Go(t *testing.T) {
	src := []byte(`package demo

const DefaultLimit = 64

var globalState int

type Store struct {
	id int
}

type Reader interface {
	Read() error
}

type AliasID = uint64

func OpenStore(path string) (*Store, error) {
	return &Store{}, nil
}

func (s *Store) FlushAll() error {
	return nil
}

func asmFastHash(p *byte) uint64

//line generated.y:1000
func afterLineDirective() {}
`)
	syms, err := Extract("go", "store.go", src)
	if err != nil {
		t.Fatalf("Extract go: %v", err)
	}
	ld := findSym(t, syms, "afterLineDirective")
	if ld.StartLine != 28 {
		t.Fatalf("expected physical line 28 ignoring //line directive, got %+v", ld)
	}

	c := findSym(t, syms, "DefaultLimit")
	if c.Kind != "const" || !c.IsDef || !c.IsExported {
		t.Fatalf("unexpected const: %+v", c)
	}
	v := findSym(t, syms, "globalState")
	if v.Kind != "var" || !v.IsDef || v.IsExported {
		t.Fatalf("unexpected var: %+v", v)
	}
	st := findSym(t, syms, "Store")
	if st.Kind != "struct" || !st.IsDef || st.StartLine != 7 || st.EndLine != 9 {
		t.Fatalf("unexpected struct: %+v", st)
	}
	iface := findSym(t, syms, "Reader")
	if iface.Kind != "interface" || !iface.IsDef {
		t.Fatalf("unexpected interface: %+v", iface)
	}
	ifaceMethod := findSym(t, syms, "Read")
	if ifaceMethod.Kind != "method" || ifaceMethod.QualifiedName != "Reader.Read" || ifaceMethod.IsDef || !ifaceMethod.IsExported {
		t.Fatalf("unexpected Go interface method: %+v", ifaceMethod)
	}
	alias := findSym(t, syms, "AliasID")
	if alias.Kind != "type" || !alias.IsDef {
		t.Fatalf("unexpected type alias: %+v", alias)
	}
	fn := findSym(t, syms, "OpenStore")
	if fn.Kind != "func" || !fn.IsDef || !fn.IsExported || fn.StartLine != 17 || fn.EndLine != 19 {
		t.Fatalf("unexpected func: %+v", fn)
	}
	m := findSym(t, syms, "FlushAll")
	if m.Kind != "method" || m.QualifiedName != "Store.FlushAll" || !m.IsDef || !m.IsExported {
		t.Fatalf("unexpected method: %+v", m)
	}
	stub := findSym(t, syms, "asmFastHash")
	if stub.Kind != "func" || stub.IsDef {
		t.Fatalf("expected bodyless Go decl IsDef=false, got %+v", stub)
	}
}

func TestExtract_C_KernelPatterns(t *testing.T) {
	header := []byte(`#ifndef _LINUX_VMSCAN_H
#define _LINUX_VMSCAN_H

#define RECLAIM_BATCH_SIZE 32
#define FOLIO_MARK_COLD(f) ((f)->flags |= 1)

struct pglist_data;

struct scan_control {
	unsigned long nr_to_reclaim;
	int priority;
};

typedef unsigned long pfn_t;

extern unsigned long shrink_folio_list(
	struct list_head *folio_list,
	struct pglist_data *pgdat,
	struct scan_control *sc);

static inline bool folio_is_reclaimable(struct folio *folio)
{
	return folio != NULL;
}
#endif
`)
	hSyms, err := Extract("c", "include/linux/vmscan.h", header)
	if err != nil {
		t.Fatalf("Extract header: %v", err)
	}
	// Empty header guard should be skipped.
	for _, s := range hSyms {
		if s.Name == "_LINUX_VMSCAN_H" {
			t.Fatalf("expected empty header guard skipped, got %+v", s)
		}
		if s.Name == "pglist_data" {
			t.Fatalf("expected forward struct decl skipped, got %+v", s)
		}
	}
	proto := findSym(t, hSyms, "shrink_folio_list")
	if proto.Kind != "func" || proto.IsDef {
		t.Fatalf("expected header prototype IsDef=false, got %+v", proto)
	}
	inlineDef := findSym(t, hSyms, "folio_is_reclaimable")
	if inlineDef.Kind != "func" || !inlineDef.IsDef || inlineDef.IsExported {
		t.Fatalf("expected static inline def IsDef=true IsExported=false, got %+v", inlineDef)
	}
	sc := findSym(t, hSyms, "scan_control")
	if sc.Kind != "struct" || !sc.IsDef {
		t.Fatalf("unexpected struct scan_control: %+v", sc)
	}
	td := findSym(t, hSyms, "pfn_t")
	if td.Kind != "type" || !td.IsDef {
		t.Fatalf("unexpected typedef pfn_t: %+v", td)
	}
	macro := findSym(t, hSyms, "FOLIO_MARK_COLD")
	if macro.Kind != "macro" || !macro.IsDef {
		t.Fatalf("unexpected macro FOLIO_MARK_COLD: %+v", macro)
	}

	impl := []byte(`#include <linux/vmscan.h>

#ifdef CONFIG_MMU
static unsigned long
shrink_folio_list(struct list_head *folio_list,
		  struct pglist_data *pgdat,
		  struct scan_control *sc)
{
	unsigned long nr_reclaimed = 0;
	return nr_reclaimed;
}
#endif

int balance_pgdat(struct pglist_data *pgdat, int order)
{
	return 0;
}
`)
	cSyms, err := Extract("c", "mm/vmscan.c", impl)
	if err != nil {
		t.Fatalf("Extract c impl: %v", err)
	}
	def := findSym(t, cSyms, "shrink_folio_list")
	if def.Kind != "func" || !def.IsDef || def.StartLine != 4 || def.EndLine != 11 {
		t.Fatalf("unexpected C function_definition: %+v", def)
	}
	if !strings.Contains(def.Sig, "shrink_folio_list(struct list_head *folio_list") {
		t.Fatalf("expected compacted multi-line signature, got %q", def.Sig)
	}
	bal := findSym(t, cSyms, "balance_pgdat")
	if bal.Kind != "func" || !bal.IsDef || !bal.IsExported {
		t.Fatalf("unexpected exported C def balance_pgdat: %+v", bal)
	}
}

func TestExtract_Cpp(t *testing.T) {
	src := []byte(`namespace storage {

void free_sync_proto(int n);

void free_sync(int n) {
	return;
}

class Engine {
public:
	int flush(int flags);
	int size() const { return 0; }
};

int Engine::flush(int flags) {
	return flags;
}

}
`)
	syms, err := Extract("cpp", "engine.cpp", src)
	if err != nil {
		t.Fatalf("Extract cpp: %v", err)
	}
	freeProto := findSym(t, syms, "free_sync_proto")
	if freeProto.Kind != "func" || freeProto.QualifiedName != "storage::free_sync_proto" || freeProto.IsDef {
		t.Fatalf("expected namespace free prototype kind=func IsDef=false, got %+v", freeProto)
	}
	freeDef := findSym(t, syms, "free_sync")
	if freeDef.Kind != "func" || freeDef.QualifiedName != "storage::free_sync" || !freeDef.IsDef {
		t.Fatalf("expected namespace free function kind=func IsDef=true, got %+v", freeDef)
	}
	cls := findSym(t, syms, "Engine")
	if cls.Kind != "class" || cls.QualifiedName != "storage::Engine" || !cls.IsDef {
		t.Fatalf("unexpected C++ class: %+v", cls)
	}
	var foundProto, foundDef bool
	for _, s := range syms {
		if s.Name == "flush" {
			if s.Kind != "method" {
				t.Fatalf("expected class member flush kind=method, got %+v", s)
			}
			if s.IsDef {
				foundDef = true
				if s.QualifiedName != "storage::Engine::flush" {
					t.Fatalf("unexpected out-of-line method qual: %+v", s)
				}
			} else {
				foundProto = true
			}
		}
	}
	if !foundProto || !foundDef {
		t.Fatalf("expected both C++ method declaration and out-of-line definition, got %+v", syms)
	}
}

func TestExtract_Rust(t *testing.T) {
	src := []byte(`pub struct BlockCache<T> {
    items: Vec<T>,
}

pub trait Evictable {
    fn evict(&mut self) -> usize;
}

impl<T> BlockCache<T> {
    pub fn insert(&mut self, item: T) {
        self.items.push(item);
    }
}

pub fn new_cache() -> BlockCache<u64> {
    BlockCache { items: Vec::new() }
}

mod storage {
    pub fn flush_all() {}
}
`)
	syms, err := Extract("rust", "cache.rs", src)
	if err != nil {
		t.Fatalf("Extract rust: %v", err)
	}
	st := findSym(t, syms, "BlockCache")
	if st.Kind != "struct" || !st.IsDef || !st.IsExported {
		t.Fatalf("unexpected rust struct: %+v", st)
	}
	tr := findSym(t, syms, "Evictable")
	if tr.Kind != "trait" || !tr.IsDef {
		t.Fatalf("unexpected rust trait: %+v", tr)
	}
	ev := findSym(t, syms, "evict")
	if ev.Kind != "method" || ev.QualifiedName != "Evictable::evict" || ev.IsDef {
		t.Fatalf("expected trait signature IsDef=false, got %+v", ev)
	}
	ins := findSym(t, syms, "insert")
	if ins.Kind != "method" || ins.QualifiedName != "BlockCache::insert" || !ins.IsDef || !ins.IsExported {
		t.Fatalf("unexpected rust impl method: %+v", ins)
	}
	fn := findSym(t, syms, "new_cache")
	if fn.Kind != "func" || !fn.IsDef || !fn.IsExported {
		t.Fatalf("unexpected rust fn: %+v", fn)
	}
	modFn := findSym(t, syms, "flush_all")
	if modFn.Kind != "func" || modFn.QualifiedName != "storage::flush_all" || !modFn.IsDef || !modFn.IsExported {
		t.Fatalf("expected inline mod fn kind=func, got %+v", modFn)
	}
}

func TestExtract_Python(t *testing.T) {
	src := []byte(`class Indexer:
    def _helper(self):
        return 1

    @staticmethod
    def build_index(path: str) -> int:
        return len(path)

def run_sync(root: str) -> None:
    pass

if True:
    def platform_hook() -> int:
        return 1
`)
	syms, err := Extract("python", "indexer.py", src)
	if err != nil {
		t.Fatalf("Extract python: %v", err)
	}
	cls := findSym(t, syms, "Indexer")
	if cls.Kind != "class" || !cls.IsDef || !cls.IsExported {
		t.Fatalf("unexpected python class: %+v", cls)
	}
	h := findSym(t, syms, "_helper")
	if h.Kind != "method" || h.QualifiedName != "Indexer._helper" || h.IsExported {
		t.Fatalf("unexpected python private method: %+v", h)
	}
	b := findSym(t, syms, "build_index")
	if b.Kind != "method" || b.QualifiedName != "Indexer.build_index" || b.StartLine != 5 {
		t.Fatalf("unexpected decorated python method: %+v", b)
	}
	fn := findSym(t, syms, "run_sync")
	if fn.Kind != "func" || !fn.IsDef || !fn.IsExported {
		t.Fatalf("unexpected python func: %+v", fn)
	}
	ph := findSym(t, syms, "platform_hook")
	if ph.Kind != "func" || !ph.IsDef || !ph.IsExported {
		t.Fatalf("expected conditional python func platform_hook, got %+v", ph)
	}
}

func TestExtract_TypeScriptAndJavaScript(t *testing.T) {
	tsSrc := []byte(`export interface SearchHit {
  id: string;
  score(): number;
}

export type ScoreKind = "bm25" | "rrf";

export class QueryEngine {
  run(q: string): SearchHit[] {
    return [];
  }
}

export function normalizeQuery(q: string): string {
  return q.trim();
}

export const buildFilter = (dir: string) => ({ dir });

export const firstArrow = () => 1,
  secondArrow = () => 2;

export declare function ambientFlush(limit: number): void;
`)
	tsSyms, err := Extract("typescript", "engine.ts", tsSrc)
	if err != nil {
		t.Fatalf("Extract typescript: %v", err)
	}
	if iface := findSym(t, tsSyms, "SearchHit"); iface.Kind != "interface" || !iface.IsExported {
		t.Fatalf("unexpected TS interface: %+v", iface)
	}
	if tp := findSym(t, tsSyms, "ScoreKind"); tp.Kind != "type" || !tp.IsExported {
		t.Fatalf("unexpected TS type: %+v", tp)
	}
	if m := findSym(t, tsSyms, "run"); m.Kind != "method" || m.QualifiedName != "QueryEngine.run" || !m.IsDef {
		t.Fatalf("unexpected TS method: %+v", m)
	}
	if fn := findSym(t, tsSyms, "normalizeQuery"); fn.Kind != "func" || !fn.IsDef || !fn.IsExported {
		t.Fatalf("unexpected TS func: %+v", fn)
	}
	if arrow := findSym(t, tsSyms, "buildFilter"); arrow.Kind != "func" || !arrow.IsDef || !arrow.IsExported {
		t.Fatalf("unexpected TS arrow func: %+v", arrow)
	}
	if amb := findSym(t, tsSyms, "ambientFlush"); amb.Kind != "func" || amb.IsDef || !amb.IsExported {
		t.Fatalf("unexpected TS ambient declare function: %+v", amb)
	}
	if im := findSym(t, tsSyms, "score"); im.Kind != "method" || im.QualifiedName != "SearchHit.score" || im.IsDef {
		t.Fatalf("unexpected TS interface method signature: %+v", im)
	}
	f1 := findSym(t, tsSyms, "firstArrow")
	f2 := findSym(t, tsSyms, "secondArrow")
	if f1.StartLine >= f2.StartLine {
		t.Fatalf("expected distinct declarator start lines for multi-declarator const, got first=%+v second=%+v", f1, f2)
	}

	jsSrc := []byte(`export class Router {
  dispatch(req) { return req; }
}
export function handleRequest(req) { return req; }
`)
	jsSyms, err := Extract("javascript", "router.js", jsSrc)
	if err != nil {
		t.Fatalf("Extract javascript: %v", err)
	}
	if m := findSym(t, jsSyms, "dispatch"); m.Kind != "method" || m.QualifiedName != "Router.dispatch" {
		t.Fatalf("unexpected JS method: %+v", m)
	}
	if fn := findSym(t, jsSyms, "handleRequest"); fn.Kind != "func" || !fn.IsExported {
		t.Fatalf("unexpected JS func: %+v", fn)
	}
}

func TestExtract_Java(t *testing.T) {
	src := []byte(`public class Compactor {
    public void compact(int level) {
        return;
    }
}
`)
	syms, err := Extract("java", "Compactor.java", src)
	if err != nil {
		t.Fatalf("Extract java: %v", err)
	}
	cls := findSym(t, syms, "Compactor")
	if cls.Kind != "class" || !cls.IsExported || !cls.IsDef {
		t.Fatalf("unexpected Java class: %+v", cls)
	}
	m := findSym(t, syms, "compact")
	if m.Kind != "method" || m.QualifiedName != "Compactor.compact" || !m.IsDef || !m.IsExported {
		t.Fatalf("unexpected Java method: %+v", m)
	}
}

func TestExtract_UnsupportedAndOversized(t *testing.T) {
	if syms, err := Extract("markdown", "README.md", []byte("# Hello\n")); err != nil || len(syms) != 0 {
		t.Fatalf("expected nil for markdown, got (%v, %v)", syms, err)
	}
	big := make([]byte, MaxSourceBytes+1)
	if syms, err := Extract("c", "big.c", big); err != nil || len(syms) != 0 {
		t.Fatalf("expected nil for oversized source, got (%v, %v)", syms, err)
	}
}
