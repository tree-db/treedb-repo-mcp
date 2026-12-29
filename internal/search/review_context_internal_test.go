package search

import (
	"testing"
)

// SetAfterMergeBaseHookForTest installs a test-only callback invoked immediately
// after git merge-base --all returns in gitResolveUniqueMergeBaseScrubbed, and
// returns a cleanup function restoring the previous hook.
func SetAfterMergeBaseHookForTest(fn func()) func() {
	var ptr *func()
	if fn != nil {
		f := fn
		ptr = &f
	}
	prev := testAfterMergeBaseHook.Swap(ptr)
	return func() {
		testAfterMergeBaseHook.Store(prev)
	}
}

func TestReviewContext_UnshadowedCallFunDirectCalls(t *testing.T) {
	const src = `package demo

import (
	"example.com/factory"
	"example.com/pkg"
	alias "example.com/aliased"
)

func example() {
	defer factory.Make()()
	defer factory.Make[int]()()
	defer func() { pkg.Fn() }()
	func(pkg interface{ Fn() }) { pkg.Fn() }(nil)
	(factory.Make())()
	(func() { alias.Run() })()
}
`
	aliases := map[string]string{
		"factory": "example.com/factory",
		"pkg":     "example.com/pkg",
		"alias":   "example.com/aliased",
	}
	got, ok := collectGoUnshadowedImportCalls("demo/example.go", []byte(src), aliases)
	if !ok {
		t.Fatal("collectGoUnshadowedImportCalls returned ok=false")
	}

	wantQual := map[string]bool{
		"factory.Make": true,
		"pkg.Fn":       true,
		"alias.Run":    true,
	}
	for q := range wantQual {
		if !got.byQual[q] {
			t.Errorf("expected byQual[%q]=true, got %+v", q, got.byQual)
		}
	}

	wantLines := []goUnshadowedCallKey{
		{line: 10, prefix: "factory", sel: "Make"},
		{line: 11, prefix: "factory", sel: "Make"},
		{line: 12, prefix: "pkg", sel: "Fn"},
		{line: 14, prefix: "factory", sel: "Make"},
		{line: 15, prefix: "alias", sel: "Run"},
	}
	for _, key := range wantLines {
		if !got.byLine[key] {
			t.Errorf("expected byLine[%+v]=true, got %+v", key, got.byLine)
		}
	}

	// Line 13 shadows pkg via the immediately invoked FuncLit parameter.
	shadowedKey := goUnshadowedCallKey{line: 13, prefix: "pkg", sel: "Fn"}
	if got.byLine[shadowedKey] {
		t.Errorf("did not expect shadowed call %+v to be recorded, got %+v", shadowedKey, got.byLine)
	}
}
