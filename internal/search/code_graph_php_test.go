package search

import (
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestPHPQualifiedNamesAndScopedTestDirs(t *testing.T) {
	cases := []struct {
		sym      string
		wantQual string
		wantBare string
		wantHas  bool
	}{
		{`App\Auth\Handler\handle`, `App\Auth\Handler`, "handle", true},
		{`App\Auth\Handler::handle`, `App\Auth\Handler`, "handle", true},
		{"storage::Engine::open", "storage::Engine", "open", true},
		{"pkg.Type.Method", "pkg.Type", "Method", true},
		{"bareFn", "", "bareFn", false},
		{`Trailing\`, "", `Trailing\`, false},
	}
	for _, tc := range cases {
		q, b, ok := store.SplitQualifiedSymbolName(tc.sym)
		if q != tc.wantQual || b != tc.wantBare || ok != tc.wantHas {
			t.Fatalf("SplitQualifiedSymbolName(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.sym, q, b, ok, tc.wantQual, tc.wantBare, tc.wantHas)
		}
		if got := bareSymbolName(tc.sym); got != tc.wantBare {
			t.Fatalf("bareSymbolName(%q) = %q, want %q", tc.sym, got, tc.wantBare)
		}
		if got := hasSymQual(tc.sym); got != tc.wantHas {
			t.Fatalf("hasSymQual(%q) = %v, want %v", tc.sym, got, tc.wantHas)
		}
	}

	if qualReceiversCompatible(`App\Auth\Service\login`, `App\Billing\Service\login`) {
		t.Fatal("expected distinct PHP namespaces to be incompatible")
	}
	if !qualReceiversCompatible(`App\Auth\Service\login`, `App\Auth\Service\login`) {
		t.Fatal("expected identical PHP qualified names to be compatible")
	}

	pathCases := []struct {
		path string
		want bool
	}{
		{"internal/spec/parser.go", false},
		{"pkg/androidtest/foo.go", false},
		{"spec/spec_helper.rb", true},
		{"spec/service_spec.rb", true},
		{"src/androidTest/kotlin/Helper.kt", true},
		{"src/commonTest/kotlin/Fake.kt", true},
		{"src/Test.kt", false},
		{"src/AuthTest.kt", true},
		{"src/Contest.cs", false},
	}
	for _, tc := range pathCases {
		if got := store.IsTestSourcePath(tc.path); got != tc.want {
			t.Fatalf("store.IsTestSourcePath(%q) = %v, want %v", tc.path, got, tc.want)
		}
		if got := isTestPath(tc.path); got != tc.want {
			t.Fatalf("isTestPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}
