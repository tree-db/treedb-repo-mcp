package symbols

import "testing"

func TestExtractWithEdges_GoCallsAndImports(t *testing.T) {
	src := []byte(`package demo

import (
	"fmt"
	"github.com/example/pkg/db"
)

type Store struct{}

func (s *Store) Open() error {
	return s.initStorage()
}

func (s *Store) initStorage() error {
	_ = len("noise")
	db.Connect()
	fmt.Println("ready")
	return nil
}

func Boot() error {
	st := &Store{}
	return st.Open()
}
`)
	syms, edges, err := ExtractWithEdges("go", "internal/demo/store.go", src)
	if err != nil {
		t.Fatalf("ExtractWithEdges: %v", err)
	}
	if len(syms) < 4 {
		t.Fatalf("expected >=4 symbols, got %d", len(syms))
	}

	hasEdge := func(callerQual, calleeQual, kind string) bool {
		for _, e := range edges {
			if e.CallerQualifiedName == callerQual && e.CalleeQualifiedName == calleeQual && e.Kind == kind {
				return true
			}
		}
		return false
	}

	if !hasEdge("Store.Open", "Store.initStorage", "calls") {
		t.Fatalf("missing receiver-resolved call Store.Open -> Store.initStorage; got %+v", edges)
	}
	if !hasEdge("Store.initStorage", "db.Connect", "calls") {
		t.Fatalf("missing call Store.initStorage -> db.Connect; got %+v", edges)
	}
	if !hasEdge("Boot", "st.Open", "calls") {
		t.Fatalf("missing call Boot -> st.Open; got %+v", edges)
	}
	if !hasEdge("internal/demo/store.go", "github.com/example/pkg/db", "imports") {
		t.Fatalf("missing import edge for github.com/example/pkg/db; got %+v", edges)
	}
	for _, e := range edges {
		if e.CalleeName == "len" {
			t.Fatalf("expected Go builtin len() to be filtered out, got %+v", e)
		}
	}
}

func TestReleaseIdlePoolsReinitializesLazily(t *testing.T) {
	src := []byte("def helper():\n    return 1\n\ndef run():\n    return helper()\n")
	syms1, edges1, err := ExtractWithEdges("python", "app/mod.py", src)
	if err != nil || len(syms1) < 2 || len(edges1) == 0 {
		t.Fatalf("initial ExtractWithEdges failed: syms=%d edges=%d err=%v", len(syms1), len(edges1), err)
	}
	ReleaseIdlePools()
	syms2, edges2, err := ExtractWithEdges("python", "app/mod.py", src)
	if err != nil || len(syms2) != len(syms1) || len(edges2) != len(edges1) {
		t.Fatalf("post-release ExtractWithEdges mismatch: syms=%d/%d edges=%d/%d err=%v", len(syms2), len(syms1), len(edges2), len(edges1), err)
	}
}

func TestExtractWithEdges_TreeSitterMultiLang(t *testing.T) {
	cases := []struct {
		lang       string
		path       string
		src        string
		wantCaller string
		wantCallee string
	}{
		{
			lang: "python",
			path: "app/service.py",
			src: `import os
def helper():
    return 1

def run_job():
    return helper()
`,
			wantCaller: "run_job",
			wantCallee: "helper",
		},
		{
			lang: "typescript",
			path: "src/api.ts",
			src: `import { db } from "./db";
export function fetchUser(id: string) {
  return db.query(id);
}
export function handleRequest(id: string) {
  return fetchUser(id);
}
`,
			wantCaller: "handleRequest",
			wantCallee: "fetchUser",
		},
		{
			lang: "rust",
			path: "src/lib.rs",
			src: `use std::fs;
fn compute() -> i32 { 42 }
pub fn entry() -> i32 {
    compute()
}
`,
			wantCaller: "entry",
			wantCallee: "compute",
		},
		{
			lang: "c",
			path: "src/core.c",
			src: `#include "core.h"
static int leaf(void) { return 1; }
int dispatch(void) { return leaf(); }
`,
			wantCaller: "dispatch",
			wantCallee: "leaf",
		},
	}

	for _, tc := range cases {
		t.Run(tc.lang, func(t *testing.T) {
			_, edges, err := ExtractWithEdges(tc.lang, tc.path, []byte(tc.src))
			if err != nil {
				t.Fatalf("ExtractWithEdges(%s): %v", tc.lang, err)
			}
			found := false
			for _, e := range edges {
				if e.Kind == "calls" && e.CallerName == tc.wantCaller && e.CalleeName == tc.wantCallee {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("%s: expected call edge %s -> %s, got %+v", tc.lang, tc.wantCaller, tc.wantCallee, edges)
			}
		})
	}
}
