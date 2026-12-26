package search_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestReviewContext_TypeScriptBarrelReexportsSuperTSXAndTests(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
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

	// Base commit: TS library with base class, barrel re-export, TSX consumer, and spec test.
	writeFile("src/core/auth.ts", `export class BaseGuard {
  verify(token: string): boolean {
    return token.length > 0;
  }
}

export function AuthBanner() {
  return null;
}
`)
	writeFile("src/index.ts", `export { BaseGuard as PublicGuard, AuthBanner } from "./core/auth";
`)
	writeFile("src/app/BarrelConsumer.ts", `import { PublicGuard } from "../index";

export function checkViaBarrel(token: string): boolean {
  return new PublicGuard().verify(token);
}
`)
	writeFile("src/app/AdminGuard.ts", `import { BaseGuard as CoreGuard } from "../core/auth";

export class AdminGuard extends CoreGuard {
  verify(token: string): boolean {
    return super.verify(token);
  }
}
`)
	writeFile("src/ui/LoginPage.tsx", `import { AuthBanner } from "../core/auth";

export function LoginPage() {
  return <section><AuthBanner /></section>;
}
`)
	writeFile("src/core/auth.spec.ts", `import { BaseGuard } from "./auth";

export function testGuard() {
  return new BaseGuard().verify("ok");
}
`)

	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base ts repo")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Head commit: modify BaseGuard.verify (add Promise.allSettled branch + decorator on class)
	// and AuthBanner without touching consumers or tests.
	writeFile("src/core/auth.ts", `@Injectable()
export class BaseGuard {
  async verify(token: string, strict = false): Promise<boolean> {
    if (strict) {
      await Promise.allSettled([]);
    }
    return token.length > 0;
  }
}

export function AuthBanner(props?: { title?: string }) {
  return props?.title ?? null;
}
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "update guard and banner")
	headSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	eng := search.NewEngine(st)
	incTests := true
	res, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
		BaseRef:      baseSHA,
		Ref:          headSHA,
		Depth:        2,
		IncludeTests: &incTests,
	})
	if err != nil {
		t.Fatalf("ReviewContext: %v", err)
	}
	if res.Snapshot == nil || res.Snapshot.Drift {
		t.Fatalf("expected verified drift=false snapshot, got %+v", res.Snapshot)
	}

	// 1. Decorator change on BaseGuard must show up in SignatureChanged / HeadSig.
	sawDecoratedGuard := false
	for _, cs := range res.ChangedSymbols {
		if cs.Name == "BaseGuard" && cs.SignatureChanged && strings.Contains(cs.HeadSig, "@Injectable()") && !strings.Contains(cs.BaseSig, "@Injectable()") {
			sawDecoratedGuard = true
		}
	}
	if !sawDecoratedGuard {
		t.Fatalf("expected BaseGuard HeadSig to include @Injectable(), got %+v", res.ChangedSymbols)
	}

	// 2. Impact must find untouched callers across barrel (src/index.ts), 2-hop
	//    renamed-barrel consumer (BarrelConsumer.ts), subclass (AdminGuard.ts), and TSX (LoginPage.tsx).
	callerPaths := make(map[string]bool)
	for _, c := range res.Impact.UntouchedCallers {
		callerPaths[c.Path] = true
	}
	for _, want := range []string{"src/index.ts", "src/app/BarrelConsumer.ts", "src/app/AdminGuard.ts", "src/ui/LoginPage.tsx"} {
		if !callerPaths[want] {
			t.Errorf("missing untouched TS/TSX caller %q; got callers=%+v", want, res.Impact.UntouchedCallers)
		}
	}

	// 3. Test coverage must classify src/core/auth.spec.ts as an existing test caller.
	if res.TestCoverage == nil || !slices.Contains(res.TestCoverage.ExistingTestCallers, "src/core/auth.spec.ts") {
		t.Fatalf("expected src/core/auth.spec.ts in ExistingTestCallers, got %+v", res.TestCoverage)
	}
}
