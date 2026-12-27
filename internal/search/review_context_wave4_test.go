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

func TestReviewContext_JavaInheritanceAnnotationsAndTests(t *testing.T) {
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

	writeFile("src/main/java/com/acme/BaseGuard.java", `package com.acme;

public class BaseGuard {
    public boolean verify(String token) {
        return token != null;
    }
}
`)
	writeFile("src/main/java/com/acme/AdminGuard.java", `package com.acme;

public class AdminGuard extends BaseGuard {
    public boolean check(String token) {
        return super.verify(token);
    }
}
`)
	writeFile("src/test/java/com/acme/BaseGuardTest.java", `package com.acme;

public class BaseGuardTest {
    public void verifiesToken() {
        new BaseGuard().verify("ok");
    }
}
`)

	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base java repo")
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

	writeFile("src/main/java/com/acme/BaseGuard.java", `package com.acme;

@Service
public class BaseGuard {
    public boolean verify(String token, boolean strict) {
        return token != null && (!strict || token.length() > 3);
    }
}
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "annotate BaseGuard")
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
	sawAnnot := false
	for _, cs := range res.ChangedSymbols {
		if cs.Name == "BaseGuard" && cs.SignatureChanged && strings.Contains(cs.HeadSig, "@Service") && !strings.Contains(cs.BaseSig, "@Service") {
			sawAnnot = true
		}
	}
	if !sawAnnot {
		t.Fatalf("expected @Service annotation change in BaseGuard HeadSig, got %+v", res.ChangedSymbols)
	}
	foundSub := false
	for _, c := range res.Impact.UntouchedCallers {
		if c.Path == "src/main/java/com/acme/AdminGuard.java" {
			foundSub = true
		}
	}
	if !foundSub {
		t.Fatalf("expected AdminGuard.java as untouched caller, got %+v", res.Impact.UntouchedCallers)
	}
	if res.TestCoverage == nil || !slices.Contains(res.TestCoverage.ExistingTestCallers, "src/test/java/com/acme/BaseGuardTest.java") {
		t.Fatalf("expected BaseGuardTest.java in ExistingTestCallers, got %+v", res.TestCoverage)
	}

	// Production files ending in lowercase "test.java" / "tests.java" must NOT be classified as test files.
	for _, prod := range []string{"src/Contest.java", "src/Latest.java", "src/Attests.java"} {
		if store.IsTestSourcePath(prod) {
			t.Errorf("expected production file %q NOT classified as test file", prod)
		}
	}
	for _, tst := range []string{"src/AuthTest.java", "src/AuthTests.java", "src/AuthTestCase.java", "src/foo_test.cpp"} {
		if !store.IsTestSourcePath(tst) {
			t.Errorf("expected test file %q classified as test file", tst)
		}
	}
}
