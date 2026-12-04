package depresolve

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestResolve_GoMod(t *testing.T) {
	dir := t.TempDir()
	goMod := `module example.com/myservice

go 1.26.0

require github.com/spf13/cobra v1.8.1

require (
	github.com/go-chi/chi/v5 v5.0.12
	github.com/aws/aws-sdk-go-v2/service/s3 v1.54.0
	github.com/legacy/pkg v2.3.4+incompatible
	github.com/snissn/gomap v0.6.2-0.20261204053322-cd580cf95be0 // indirect
	google.golang.org/grpc v1.64.0
	gopkg.in/yaml.v3 v3.0.1 // indirect
	example.com/custom v1.0.0
)

replace example.com/custom => github.com/acme/custom-lib v1.4.2
`
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Resolve(ResolveOptions{
		Dir:       dir,
		Ecosystem: "go",
	})
	if err != nil {
		t.Fatalf("Resolve go.mod: %v", err)
	}
	byName := indexDeps(res.Dependencies)

	check := func(name, wantVer, wantRepo string, wantDirect bool, wantFirstTag string) {
		t.Helper()
		d, ok := byName[name]
		if !ok {
			t.Fatalf("missing dependency %q in %+v", name, res.Dependencies)
		}
		if d.Version != wantVer {
			t.Errorf("%s: Version = %q, want %q", name, d.Version, wantVer)
		}
		if d.GitHubRepo != wantRepo {
			t.Errorf("%s: GitHubRepo = %q, want %q", name, d.GitHubRepo, wantRepo)
		}
		if d.Direct != wantDirect {
			t.Errorf("%s: Direct = %v, want %v", name, d.Direct, wantDirect)
		}
		if wantFirstTag != "" && (len(d.CandidateTags) == 0 || d.CandidateTags[0] != wantFirstTag) {
			t.Errorf("%s: CandidateTags = %v, want first %q", name, d.CandidateTags, wantFirstTag)
		}
	}

	check("github.com/spf13/cobra", "v1.8.1", "spf13/cobra", true, "v1.8.1")
	check("github.com/go-chi/chi/v5", "v5.0.12", "go-chi/chi", true, "v5.0.12")
	check("github.com/aws/aws-sdk-go-v2/service/s3", "v1.54.0", "aws/aws-sdk-go-v2", true, "service/s3/v1.54.0")
	check("github.com/legacy/pkg", "v2.3.4", "legacy/pkg", true, "v2.3.4")
	check("github.com/snissn/gomap", "v0.6.2-0.20261204053322-cd580cf95be0", "snissn/gomap", false, "v0.6.2-0.20261204053322-cd580cf95be0")
	check("google.golang.org/grpc", "v1.64.0", "grpc/grpc-go", true, "v1.64.0")
	check("gopkg.in/yaml.v3", "v3.0.1", "go-yaml/yaml", false, "v3.0.1")
	check("example.com/custom", "v1.4.2", "acme/custom-lib", true, "v1.4.2")

	// Verify +incompatible preserved in RawVersion.
	if got := byName["github.com/legacy/pkg"].RawVersion; got != "v2.3.4+incompatible" {
		t.Errorf("RawVersion = %q, want v2.3.4+incompatible", got)
	}

	// Verify --package short name matching for Go modules.
	cobraRes, err := Resolve(ResolveOptions{Dir: dir, Package: "cobra"})
	if err != nil {
		t.Fatalf("Resolve --package cobra: %v", err)
	}
	if len(cobraRes.Dependencies) != 1 || cobraRes.Dependencies[0].GitHubRepo != "spf13/cobra" {
		t.Fatalf("unexpected cobra filter result: %+v", cobraRes.Dependencies)
	}
}

func TestResolve_NPM_PackageLockV3_V1_Pnpm_Yarn_PackageJSON(t *testing.T) {
	t.Run("package-lock-v3", func(t *testing.T) {
		dir := t.TempDir()
		lock := `{
  "name": "webapp",
  "lockfileVersion": 3,
  "packages": {
    "": {
      "dependencies": {
        "react": "^18.3.1",
        "zod": "^3.23.8"
      }
    },
    "node_modules/react": {
      "version": "18.3.1"
    },
    "node_modules/zod": {
      "version": "3.23.8"
    },
    "node_modules/zod/node_modules/loose-envify": {
      "version": "1.4.0"
    }
  }
}`
		if err := os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte(lock), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Resolve(ResolveOptions{Dir: dir, Ecosystem: "npm"})
		if err != nil {
			t.Fatalf("Resolve package-lock v3: %v", err)
		}
		byName := indexDeps(res.Dependencies)
		if byName["react"].Version != "18.3.1" || byName["react"].GitHubRepo != "facebook/react" || !byName["react"].Direct {
			t.Fatalf("unexpected react dep: %+v", byName["react"])
		}
		if byName["zod"].Version != "3.23.8" || byName["zod"].GitHubRepo != "colinhacks/zod" {
			t.Fatalf("unexpected zod dep: %+v", byName["zod"])
		}
		if byName["loose-envify"].Version != "1.4.0" || byName["loose-envify"].Direct {
			t.Fatalf("unexpected transitive dep: %+v", byName["loose-envify"])
		}
	})

	t.Run("package-lock-v1", func(t *testing.T) {
		dir := t.TempDir()
		lock := `{
  "name": "legacy-app",
  "lockfileVersion": 1,
  "dependencies": {
    "express": {
      "version": "4.19.2",
      "dependencies": {
        "qs": {
          "version": "6.11.0"
        }
      }
    }
  }
}`
		if err := os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte(lock), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Resolve(ResolveOptions{Dir: dir})
		if err != nil {
			t.Fatalf("Resolve package-lock v1: %v", err)
		}
		byName := indexDeps(res.Dependencies)
		if byName["express"].Version != "4.19.2" || byName["express"].GitHubRepo != "expressjs/express" || !byName["express"].Direct {
			t.Fatalf("unexpected express dep: %+v", byName["express"])
		}
		if byName["qs"].Version != "6.11.0" || byName["qs"].Direct {
			t.Fatalf("unexpected qs dep: %+v", byName["qs"])
		}
	})

	t.Run("pnpm-lock", func(t *testing.T) {
		dir := t.TempDir()
		lock := `lockfileVersion: '9.0'
importers:
  .:
    dependencies:
      next:
        specifier: ^14.2.3
        version: 14.2.3(react@18.3.1)
      vite:
        specifier: ^5.2.0
        version: 5.2.11
packages:
  next@14.2.3(react@18.3.1):
    resolution: {integrity: sha512-abc}
  /vite@5.2.11:
    resolution: {integrity: sha512-def}
  '@types/node@20.11.0':
    resolution: {integrity: sha512-ghi}
`
		if err := os.WriteFile(filepath.Join(dir, "pnpm-lock.yaml"), []byte(lock), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Resolve(ResolveOptions{Dir: dir})
		if err != nil {
			t.Fatalf("Resolve pnpm-lock: %v", err)
		}
		byName := indexDeps(res.Dependencies)
		if byName["next"].Version != "14.2.3" || byName["next"].GitHubRepo != "vercel/next.js" || !byName["next"].Direct {
			t.Fatalf("unexpected next dep: %+v", byName["next"])
		}
		if byName["vite"].Version != "5.2.11" || byName["vite"].GitHubRepo != "vitejs/vite" || !byName["vite"].Direct {
			t.Fatalf("unexpected vite dep: %+v", byName["vite"])
		}
		if byName["@types/node"].Version != "20.11.0" {
			t.Fatalf("unexpected @types/node dep: %+v", byName["@types/node"])
		}
	})

	t.Run("yarn-v1-and-berry", func(t *testing.T) {
		dir := t.TempDir()
		lock := `# yarn lockfile v1

__metadata:
  version: 8

"react@^18.2.0, react@^18.3.0":
  version "18.3.1"
  resolved "https://registry.yarnpkg.com/react/-/react-18.3.1.tgz"

"typescript@npm:^5.4.0":
  version: 5.4.5
  resolution: "typescript@npm:5.4.5"

"@trpc/server@npm:^10.45.0":
  version: 10.45.2
`
		if err := os.WriteFile(filepath.Join(dir, "yarn.lock"), []byte(lock), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Resolve(ResolveOptions{Dir: dir})
		if err != nil {
			t.Fatalf("Resolve yarn.lock: %v", err)
		}
		byName := indexDeps(res.Dependencies)
		if byName["react"].Version != "18.3.1" || byName["react"].GitHubRepo != "facebook/react" {
			t.Fatalf("unexpected react dep: %+v", byName["react"])
		}
		if byName["typescript"].Version != "5.4.5" || byName["typescript"].GitHubRepo != "microsoft/TypeScript" {
			t.Fatalf("unexpected typescript dep: %+v", byName["typescript"])
		}
		if byName["@trpc/server"].Version != "10.45.2" || byName["@trpc/server"].GitHubRepo != "trpc/trpc" {
			t.Fatalf("unexpected @trpc/server dep: %+v", byName["@trpc/server"])
		}
	})

	t.Run("package-json-fallback", func(t *testing.T) {
		dir := t.TempDir()
		pkg := `{"name":"app","dependencies":{"zod":"^3.23.0"},"devDependencies":{"vitest":"~1.6.0"}}`
		if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkg), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Resolve(ResolveOptions{Dir: dir})
		if err != nil {
			t.Fatalf("Resolve package.json: %v", err)
		}
		byName := indexDeps(res.Dependencies)
		if byName["zod"].Version != "3.23.0" || byName["zod"].RawVersion != "^3.23.0" || !byName["zod"].Direct {
			t.Fatalf("unexpected zod fallback dep: %+v", byName["zod"])
		}
		if byName["vitest"].Version != "1.6.0" || byName["vitest"].GitHubRepo != "vitest-dev/vitest" {
			t.Fatalf("unexpected vitest fallback dep: %+v", byName["vitest"])
		}
	})
}

func TestResolve_CargoLockAndTomlFallback(t *testing.T) {
	t.Run("cargo-lock", func(t *testing.T) {
		dir := t.TempDir()
		cargoToml := `[package]
name = "myapp"
version = "0.1.0"

[dependencies]
tokio = { version = "1.38", features = ["full"] }
axum = "0.7.5"
`
		cargoLock := `version = 3

[[package]]
name = "myapp"
version = "0.1.0"

[[package]]
name = "tokio"
version = "1.38.0"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "axum"
version = "0.7.5"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "serde"
version = "1.0.203"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "custom-crate"
version = "0.2.0"
source = "git+https://github.com/acme/custom-crate.git?tag=v0.2.0#abcdef"
`
		if err := os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte(cargoToml), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "Cargo.lock"), []byte(cargoLock), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Resolve(ResolveOptions{Dir: dir, Ecosystem: "cargo"})
		if err != nil {
			t.Fatalf("Resolve Cargo.lock: %v", err)
		}
		byName := indexDeps(res.Dependencies)
		if _, hasRoot := byName["myapp"]; hasRoot {
			t.Fatalf("expected root crate myapp to be omitted")
		}
		if byName["tokio"].Version != "1.38.0" || byName["tokio"].GitHubRepo != "tokio-rs/tokio" || !byName["tokio"].Direct {
			t.Fatalf("unexpected tokio dep: %+v", byName["tokio"])
		}
		if byName["serde"].Version != "1.0.203" || byName["serde"].GitHubRepo != "serde-rs/serde" || byName["serde"].Direct {
			t.Fatalf("unexpected serde dep: %+v", byName["serde"])
		}
		if byName["custom-crate"].GitHubRepo != "acme/custom-crate" || byName["custom-crate"].ResolvedBy != "direct" {
			t.Fatalf("unexpected custom-crate dep: %+v", byName["custom-crate"])
		}
	})

	t.Run("cargo-toml-fallback", func(t *testing.T) {
		dir := t.TempDir()
		cargoToml := `[package]
name = "fallback-app"

[dependencies]
clap = { version = "4.5.4", features = ["derive"] }
serde = "1.0.200"

[dependencies.mygit]
git = "https://github.com/org/mygit"
tag = "v0.9.1"
`
		if err := os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte(cargoToml), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Resolve(ResolveOptions{Dir: dir})
		if err != nil {
			t.Fatalf("Resolve Cargo.toml: %v", err)
		}
		byName := indexDeps(res.Dependencies)
		if byName["clap"].Version != "4.5.4" || byName["clap"].GitHubRepo != "clap-rs/clap" {
			t.Fatalf("unexpected clap dep: %+v", byName["clap"])
		}
		if byName["mygit"].GitHubRepo != "org/mygit" || byName["mygit"].Version != "v0.9.1" {
			t.Fatalf("unexpected mygit dep: %+v", byName["mygit"])
		}
	})
}

func TestResolve_Python_UV_Poetry_PyProject_Requirements(t *testing.T) {
	t.Run("uv-lock", func(t *testing.T) {
		dir := t.TempDir()
		pyproject := `[project]
name = "demo"
dependencies = [
  "fastapi>=0.111.0",
]
`
		uvLock := `version = 1

[[package]]
name = "fastapi"
version = "0.111.0"
source = { registry = "https://pypi.org/simple" }

[[package]]
name = "pydantic"
version = "2.7.4"
source = { registry = "https://pypi.org/simple" }

[[package]]
name = "internal-sdk"
version = "1.2.3"
source = { git = "https://github.com/acme/internal-sdk.git?tag=v1.2.3" }
`
		if err := os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte(pyproject), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "uv.lock"), []byte(uvLock), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Resolve(ResolveOptions{Dir: dir, Ecosystem: "pypi"})
		if err != nil {
			t.Fatalf("Resolve uv.lock: %v", err)
		}
		byName := indexDeps(res.Dependencies)
		if byName["fastapi"].Version != "0.111.0" || byName["fastapi"].GitHubRepo != "fastapi/fastapi" || !byName["fastapi"].Direct {
			t.Fatalf("unexpected fastapi dep: %+v", byName["fastapi"])
		}
		if byName["pydantic"].Version != "2.7.4" || byName["pydantic"].GitHubRepo != "pydantic/pydantic" || byName["pydantic"].Direct {
			t.Fatalf("unexpected pydantic dep: %+v", byName["pydantic"])
		}
		if byName["internal-sdk"].GitHubRepo != "acme/internal-sdk" {
			t.Fatalf("unexpected internal-sdk dep: %+v", byName["internal-sdk"])
		}
	})

	t.Run("poetry-lock", func(t *testing.T) {
		dir := t.TempDir()
		poetryLock := `[[package]]
name = "pytest"
version = "8.2.2"

[[package]]
name = "gitpkg"
version = "0.5.0"

[package.source]
type = "git"
url = "https://github.com/acme/gitpkg.git"
`
		if err := os.WriteFile(filepath.Join(dir, "poetry.lock"), []byte(poetryLock), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Resolve(ResolveOptions{Dir: dir})
		if err != nil {
			t.Fatalf("Resolve poetry.lock: %v", err)
		}
		byName := indexDeps(res.Dependencies)
		if byName["pytest"].Version != "8.2.2" || byName["pytest"].GitHubRepo != "pytest-dev/pytest" {
			t.Fatalf("unexpected pytest dep: %+v", byName["pytest"])
		}
		if byName["gitpkg"].GitHubRepo != "acme/gitpkg" {
			t.Fatalf("unexpected gitpkg dep: %+v", byName["gitpkg"])
		}
	})

	t.Run("requirements-txt", func(t *testing.T) {
		dir := t.TempDir()
		req := `# comment
-r other.txt
requests[security]==2.32.3 ; python_version >= "3.8"
numpy>=1.26.4,<2.0.0
torch==2.3.1
mygitlib @ git+https://github.com/acme/mygitlib.git@v0.4.0
`
		if err := os.WriteFile(filepath.Join(dir, "requirements.txt"), []byte(req), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Resolve(ResolveOptions{Dir: dir})
		if err != nil {
			t.Fatalf("Resolve requirements.txt: %v", err)
		}
		byName := indexDeps(res.Dependencies)
		if byName["requests"].Version != "2.32.3" || byName["requests"].GitHubRepo != "psf/requests" {
			t.Fatalf("unexpected requests dep: %+v", byName["requests"])
		}
		if byName["numpy"].Version != "1.26.4" || byName["numpy"].GitHubRepo != "numpy/numpy" {
			t.Fatalf("unexpected numpy dep: %+v", byName["numpy"])
		}
		if byName["torch"].Version != "2.3.1" || byName["torch"].GitHubRepo != "pytorch/pytorch" {
			t.Fatalf("unexpected torch dep: %+v", byName["torch"])
		}
		if byName["mygitlib"].GitHubRepo != "acme/mygitlib" || byName["mygitlib"].Version != "v0.4.0" {
			t.Fatalf("unexpected mygitlib dep: %+v", byName["mygitlib"])
		}
	})
}

func TestResolve_MapOverridesAndSecurityValidation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "requirements.txt"), []byte("requests==2.32.3\ncustom-pkg==1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Resolve(ResolveOptions{
		Dir: dir,
		MapOverrides: map[string]string{
			"requests":   "myfork/requests-fork",
			"custom-pkg": "acme/custom-pkg",
		},
	})
	if err != nil {
		t.Fatalf("Resolve with overrides: %v", err)
	}
	byName := indexDeps(res.Dependencies)
	if byName["requests"].GitHubRepo != "myfork/requests-fork" || byName["requests"].ResolvedBy != "override" {
		t.Fatalf("expected override to win over builtin, got %+v", byName["requests"])
	}
	if byName["custom-pkg"].GitHubRepo != "acme/custom-pkg" || byName["custom-pkg"].ResolvedBy != "override" {
		t.Fatalf("expected override for custom-pkg, got %+v", byName["custom-pkg"])
	}

	// Reject unsafe owner/repo slugs.
	for _, bad := range []string{"../evil", "owner/..", "owner/repo/extra", "owner/bad repo", "onlyone", "./repo", "owner/a..b"} {
		if _, err := ValidateGitHubRepo(bad); err == nil {
			t.Errorf("ValidateGitHubRepo(%q) = nil, want error", bad)
		}
		if _, err := Resolve(ResolveOptions{Dir: dir, MapOverrides: map[string]string{"x": bad}}); err == nil {
			t.Errorf("Resolve with bad --map %q succeeded, want error", bad)
		}
	}

	// Reject unsafe tag traversal.
	for _, badTag := range []string{"", "../v1.0.0", "a/../b", "/v1.0.0", "v1.0.0/", "a\\b", "v1 0", "./v1"} {
		if err := ValidateTag(badTag); err == nil {
			t.Errorf("ValidateTag(%q) = nil, want error", badTag)
		}
	}

	// CandidateTags deterministic output and traversal filtering.
	got := CandidateTags(EcosystemNPM, "react", "18.3.1")
	want := []string{"v18.3.1", "18.3.1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CandidateTags = %v, want %v", got, want)
	}
	if bad := CandidateTags(EcosystemNPM, "evil", "../1.0.0"); len(bad) != 0 {
		t.Fatalf("expected traversal version to produce 0 candidate tags, got %v", bad)
	}

	// Bounded reader rejects oversized files.
	bigPath := filepath.Join(dir, "big.lock")
	if err := os.WriteFile(bigPath, []byte(strings.Repeat("a", 128)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readBoundedFile(bigPath, 64); err == nil {
		t.Fatalf("expected readBoundedFile to reject file > maxBytes")
	}
}

func indexDeps(deps []Dependency) map[string]Dependency {
	out := make(map[string]Dependency, len(deps))
	for _, d := range deps {
		out[d.Name] = d
	}
	return out
}

func TestResolve_MultiVersionReplaceAndQuotedBrackets(t *testing.T) {
	t.Run("cargo-multi-version-preserved", func(t *testing.T) {
		dir := t.TempDir()
		lock := `[[package]]
name = "rand"
version = "0.8.5"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "rand"
version = "0.9.0"
source = "registry+https://github.com/rust-lang/crates.io-index"
`
		if err := os.WriteFile(filepath.Join(dir, "Cargo.lock"), []byte(lock), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Resolve(ResolveOptions{Dir: dir})
		if err != nil {
			t.Fatalf("Resolve Cargo.lock: %v", err)
		}
		vers := map[string]bool{}
		for _, d := range res.Dependencies {
			if d.Name == "rand" {
				vers[d.Version] = true
			}
		}
		if !vers["0.8.5"] || !vers["0.9.0"] {
			t.Fatalf("expected both rand 0.8.5 and 0.9.0 preserved, got %+v", res.Dependencies)
		}
	})

	t.Run("gomod-replace-prefers-replacement-repo", func(t *testing.T) {
		dir := t.TempDir()
		gomod := `module example.com/app
go 1.26
require github.com/spf13/cobra v1.8.0
replace github.com/spf13/cobra => github.com/acme/cobra/submod v1.9.0
`
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(gomod), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Resolve(ResolveOptions{Dir: dir})
		if err != nil {
			t.Fatalf("Resolve go.mod: %v", err)
		}
		byName := indexDeps(res.Dependencies)
		got := byName["github.com/spf13/cobra"]
		if got.GitHubRepo != "acme/cobra" || got.Version != "v1.9.0" {
			t.Fatalf("expected replacement acme/cobra@v1.9.0, got %+v", got)
		}
		foundSubTag := false
		for _, tag := range got.CandidateTags {
			if tag == "submod/v1.9.0" {
				foundSubTag = true
			}
		}
		if !foundSubTag {
			t.Fatalf("expected submod/v1.9.0 candidate tag from replacement path, got %v", got.CandidateTags)
		}
	})

	t.Run("pyproject-quoted-extras-brackets", func(t *testing.T) {
		dir := t.TempDir()
		toml := `[project]
name = "demo"
dependencies = [
  "requests[security]==2.32.0",
  "fastapi==0.111.0",
]
[project.optional-dependencies]
dev = ["pytest[extra]==8.2.2", "pydantic==2.7.0"]
`
		if err := os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte(toml), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Resolve(ResolveOptions{Dir: dir})
		if err != nil {
			t.Fatalf("Resolve pyproject.toml: %v", err)
		}
		byName := indexDeps(res.Dependencies)
		for _, want := range []string{"requests", "fastapi", "pytest", "pydantic"} {
			if _, ok := byName[want]; !ok {
				t.Fatalf("missing %q after quoted extras bracket; got %+v", want, res.Dependencies)
			}
		}
	})
}

func TestResolve_SubmoduleScopedAndGitRefTags(t *testing.T) {
	// Go submodule CandidateTags must stay scoped to submodule tags only.
	subTags := CandidateTags(EcosystemGo, "github.com/aws/aws-sdk-go-v2/service/s3", "v1.54.0")
	wantSub := []string{"service/s3/v1.54.0", "service/s3/1.54.0"}
	if len(subTags) != len(wantSub) || subTags[0] != wantSub[0] || subTags[1] != wantSub[1] {
		t.Fatalf("submodule CandidateTags = %v, want %v", subTags, wantSub)
	}

	// Cargo.lock Git dependencies must use ?tag= when present and avoid
	// substituting declared semver when pinned to a commit/branch without a tag.
	dir := t.TempDir()
	cargoLock := `version = 3

[[package]]
name = "tagged-lib"
version = "0.2.0"
source = "git+https://github.com/acme/tagged-lib?tag=patched#1111111111111111111111111111111111111111"

[[package]]
name = "rev-lib"
version = "0.3.0"
source = "git+https://github.com/acme/rev-lib#2222222222222222222222222222222222222222"
`
	if err := os.WriteFile(filepath.Join(dir, "Cargo.lock"), []byte(cargoLock), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := Resolve(ResolveOptions{Dir: dir})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	byName := map[string]Dependency{}
	for _, d := range res.Dependencies {
		byName[d.Name] = d
	}
	tagged := byName["tagged-lib"]
	if len(tagged.CandidateTags) != 1 || tagged.CandidateTags[0] != "patched" {
		t.Fatalf("tagged-lib CandidateTags = %v, want [patched]", tagged.CandidateTags)
	}
	rev := byName["rev-lib"]
	if len(rev.CandidateTags) != 0 {
		t.Fatalf("rev-lib CandidateTags = %v, want empty", rev.CandidateTags)
	}
}
