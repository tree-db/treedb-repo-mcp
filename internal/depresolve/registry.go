package depresolve

import (
	"fmt"
	"net/url"
	"strings"
)

// ValidateGitHubRepo strictly validates an "<owner>/<repo>" slug against
// ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ and rejects "." / ".." traversal segments.
func ValidateGitHubRepo(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.Count(s, "/") != 1 {
		return "", fmt.Errorf("depresolve: invalid GitHub repo %q (expected <owner>/<repo>)", raw)
	}
	owner, repo, _ := strings.Cut(s, "/")
	if err := validateSlugSegment("owner", owner); err != nil {
		return "", err
	}
	if err := validateSlugSegment("repo", repo); err != nil {
		return "", err
	}
	return owner + "/" + repo, nil
}

func validateSlugSegment(label, s string) error {
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") {
		return fmt.Errorf("depresolve: invalid GitHub %s %q", label, s)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '_' || c == '.' || c == '-'
		if !ok {
			return fmt.Errorf("depresolve: invalid character %q in GitHub %s %q", c, label, s)
		}
	}
	return nil
}

// ValidateTag rejects empty tags, whitespace, backslashes, control characters,
// and path traversal segments ("." or "..").
func ValidateTag(tag string) error {
	if tag == "" || strings.TrimSpace(tag) != tag {
		return fmt.Errorf("depresolve: invalid tag %q", tag)
	}
	if strings.HasPrefix(tag, "/") || strings.HasSuffix(tag, "/") || strings.Contains(tag, "\\") {
		return fmt.Errorf("depresolve: invalid tag %q", tag)
	}
	if strings.Contains(tag, "..") {
		return fmt.Errorf("depresolve: tag %q contains path traversal", tag)
	}
	for i := 0; i < len(tag); i++ {
		c := tag[i]
		if c < 0x20 || c == 0x7f || c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			return fmt.Errorf("depresolve: invalid control/whitespace character in tag %q", tag)
		}
	}
	for _, seg := range strings.Split(tag, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("depresolve: invalid path segment %q in tag %q", seg, tag)
		}
	}
	return nil
}

// ExtractGitHubRepoFromURL extracts a validated "<owner>/<repo>" (and optional
// subpath after <owner>/<repo>) from a Go module path or git/HTTPS GitHub URL.
func ExtractGitHubRepoFromURL(raw string) (string, string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", false
	}
	// Strip Cargo/pip/npm VCS prefixes like "git+", "registry+", "github:".
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "registry+") {
		return "", "", false
	}
	if strings.HasPrefix(lower, "git+") {
		s = s[4:]
		lower = strings.ToLower(s)
	}
	if strings.HasPrefix(lower, "github:") {
		s = "github.com/" + strings.TrimPrefix(s[len("github:"):], "/")
		lower = strings.ToLower(s)
	}
	// Strip fragment / query / @ref suffixes on git URLs.
	if idx := strings.IndexAny(s, "#?"); idx >= 0 {
		s = s[:idx]
		lower = strings.ToLower(s)
	}

	var rest string
	switch {
	case strings.HasPrefix(lower, "https://github.com/"):
		rest = s[len("https://github.com/"):]
	case strings.HasPrefix(lower, "http://github.com/"):
		rest = s[len("http://github.com/"):]
	case strings.HasPrefix(lower, "ssh://git@github.com/"):
		rest = s[len("ssh://git@github.com/"):]
	case strings.HasPrefix(lower, "git://github.com/"):
		rest = s[len("git://github.com/"):]
	case strings.HasPrefix(lower, "git@github.com:"):
		rest = s[len("git@github.com:"):]
	case strings.HasPrefix(lower, "github.com/"):
		rest = s[len("github.com/"):]
	default:
		if u, err := url.Parse(s); err == nil && strings.EqualFold(u.Hostname(), "github.com") {
			rest = strings.TrimPrefix(u.Path, "/")
		} else {
			return "", "", false
		}
	}

	rest = strings.TrimPrefix(rest, "/")
	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		return "", "", false
	}
	owner := parts[0]
	repoPart := parts[1]
	// Strip optional "@ref" attached to repo name (e.g. git+https://github.com/a/b@v1.0.0)
	if idx := strings.IndexByte(repoPart, '@'); idx >= 0 {
		repoPart = repoPart[:idx]
	}
	repoPart = strings.TrimSuffix(repoPart, ".git")

	validated, err := ValidateGitHubRepo(owner + "/" + repoPart)
	if err != nil {
		return "", "", false
	}
	if strings.EqualFold(validated, "rust-lang/crates.io-index") {
		return "", "", false
	}

	subPath := ""
	if len(parts) > 2 {
		subSegs := make([]string, 0, len(parts)-2)
		for _, seg := range parts[2:] {
			if idx := strings.IndexByte(seg, '@'); idx >= 0 {
				seg = seg[:idx]
			}
			if seg != "" {
				subSegs = append(subSegs, seg)
			}
		}
		subPath = strings.Join(subSegs, "/")
	}
	return validated, subPath, true
}

// isGoMajorVersionSegment reports whether s is a Go semantic import major
// version path segment such as "v2", "v3", "v12".
func isGoMajorVersionSegment(s string) bool {
	if len(s) < 2 || s[0] != 'v' {
		return false
	}
	if s[1] < '2' || s[1] > '9' {
		if len(s) == 2 {
			return false
		}
		if s[1] < '1' || s[1] > '9' {
			return false
		}
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// goSubmodulePrefix returns the submodule tag prefix for a Go module path like
// "github.com/owner/repo/sub/pkg/v2" -> "sub/pkg", or "" for root modules.
func goSubmodulePrefix(modulePath string) string {
	_, subPath, ok := ExtractGitHubRepoFromURL(modulePath)
	if !ok || subPath == "" {
		return ""
	}
	segs := strings.Split(subPath, "/")
	if len(segs) > 0 && isGoMajorVersionSegment(segs[len(segs)-1]) {
		segs = segs[:len(segs)-1]
	}
	if len(segs) == 0 {
		return ""
	}
	prefix := strings.Join(segs, "/")
	if err := ValidateTag(prefix); err != nil {
		return ""
	}
	return prefix
}

// ResolveGitHubRepo maps a dependency to a validated "<owner>/<repo>" using:
// (1) explicit MapOverrides, (2) direct github.com module/source URLs,
// (3) Go vanity rules (gopkg.in), and (4) the curated built-in map.
func ResolveGitHubRepo(ecosystem, name, sourceURL string, overrides map[string]string) (string, string) {
	// (1) Explicit --map overrides take highest precedence.
	if len(overrides) > 0 {
		candidates := []string{
			ecosystem + ":" + name,
			name,
			strings.ToLower(ecosystem + ":" + name),
			strings.ToLower(name),
		}
		if ecosystem == EcosystemPyPI {
			normPy := normalizePyPIName(name)
			candidates = append(candidates, ecosystem+":"+normPy, normPy)
		}
		for _, k := range candidates {
			if rawRepo, ok := overrides[k]; ok {
				if valid, err := ValidateGitHubRepo(rawRepo); err == nil {
					return valid, "override"
				}
			}
		}
		// Case-insensitive scan of overrides map for convenience.
		lowerName := strings.ToLower(strings.TrimSpace(name))
		for k, v := range overrides {
			lk := strings.ToLower(strings.TrimSpace(k))
			if lk == lowerName || lk == ecosystem+":"+lowerName || (ecosystem == EcosystemPyPI && normalizePyPIName(lk) == normalizePyPIName(name)) {
				if valid, err := ValidateGitHubRepo(v); err == nil {
					return valid, "override"
				}
			}
		}
	}

	// (2) Effective source URL (e.g. Go replace directive or lockfile git URL)
	// takes precedence over the original module path.
	if src := strings.TrimSpace(sourceURL); src != "" {
		// Local filesystem path dependencies (./, ../, /, file:) must never
		// fall back to upstream GitHub repos or builtinRepoMap.
		if strings.HasPrefix(src, ".") || strings.HasPrefix(src, "/") || strings.HasPrefix(src, "file:") {
			return "", ""
		}
		if repo, _, ok := ExtractGitHubRepoFromURL(src); ok {
			return repo, "direct"
		}
		// For an explicit Go replace directive pointing at a non-GitHub host,
		// do not fall back to the original replaced module; require an override.
		if ecosystem == EcosystemGo {
			return "", ""
		}
	}
	if repo, _, ok := ExtractGitHubRepoFromURL(name); ok {
		return repo, "direct"
	}

	// (3) Go gopkg.in vanity rules:
	//   gopkg.in/pkg.v3 -> go-pkg/pkg
	//   gopkg.in/user/pkg.v3 -> user/pkg
	if ecosystem == EcosystemGo && strings.HasPrefix(name, "gopkg.in/") {
		if repo, ok := resolveGoPkgIn(name); ok {
			return repo, "direct"
		}
	}

	// (4) Curated built-in registry map.
	if m, ok := builtinRepoMap[ecosystem]; ok {
		if repo, found := lookupBuiltin(ecosystem, m, name); found {
			return repo, "builtin"
		}
	}
	return "", ""
}

func resolveGoPkgIn(modPath string) (string, bool) {
	rest := strings.TrimPrefix(modPath, "gopkg.in/")
	parts := strings.Split(rest, "/")
	stripVer := func(s string) string {
		if idx := strings.Index(s, ".v"); idx > 0 {
			return s[:idx]
		}
		return s
	}
	var candidate string
	if len(parts) == 1 {
		pkg := stripVer(parts[0])
		candidate = "go-" + pkg + "/" + pkg
	} else if len(parts) >= 2 {
		candidate = parts[0] + "/" + stripVer(parts[1])
	}
	if candidate == "" {
		return "", false
	}
	valid, err := ValidateGitHubRepo(candidate)
	if err != nil {
		return "", false
	}
	return valid, true
}

func normalizePyPIName(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = strings.ReplaceAll(s, "_", "-")
	s = strings.ReplaceAll(s, ".", "-")
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	return s
}

func lookupBuiltin(ecosystem string, m map[string]string, name string) (string, bool) {
	trimmed := strings.TrimSpace(name)
	if repo, ok := m[trimmed]; ok {
		return repo, true
	}
	lower := strings.ToLower(trimmed)
	if repo, ok := m[lower]; ok {
		return repo, true
	}
	if ecosystem == EcosystemPyPI {
		if repo, ok := m[normalizePyPIName(trimmed)]; ok {
			return repo, true
		}
	}
	if ecosystem == EcosystemGo {
		// Match prefix for Go vanity submodules (e.g. "google.golang.org/grpc/codes").
		bestLen := 0
		bestRepo := ""
		for k, v := range m {
			if strings.HasPrefix(lower, k+"/") && len(k) > bestLen {
				bestLen = len(k)
				bestRepo = v
			}
		}
		if bestRepo != "" {
			return bestRepo, true
		}
	}
	return "", false
}

// CandidateTags generates deterministic, validated GitHub release tag
// candidates for a dependency version (e.g. "v1.2.3", "1.2.3", and
// "<subpkg>/v1.2.3" for Go submodules).
func CandidateTags(ecosystem, name, version string) []string {
	v := strings.TrimSpace(version)
	if v == "" || v == "*" || strings.EqualFold(v, "latest") {
		return nil
	}
	v = strings.TrimSuffix(v, "+incompatible")
	bare := strings.TrimPrefix(v, "v")
	if bare == "" {
		return nil
	}
	vTag := "v" + bare

	var raw []string
	if ecosystem == EcosystemGo {
		if sub := goSubmodulePrefix(name); sub != "" {
			raw = append(raw, sub+"/"+vTag, sub+"/"+bare)
		} else {
			raw = append(raw, vTag, bare)
		}
	} else {
		raw = append(raw, vTag, bare)
	}

	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, t := range raw {
		if err := ValidateTag(t); err != nil {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

// builtinRepoMap is a deterministic curated map of popular packages to their
// canonical GitHub <owner>/<repo> across Go, npm, Cargo, and PyPI.
var builtinRepoMap = map[string]map[string]string{
	EcosystemGo: {
		"cobra":                            "spf13/cobra",
		"gin":                              "gin-gonic/gin",
		"chi":                              "go-chi/chi",
		"grpc":                             "grpc/grpc-go",
		"google.golang.org/grpc":           "grpc/grpc-go",
		"protobuf":                         "protocolbuffers/protobuf-go",
		"google.golang.org/protobuf":       "protocolbuffers/protobuf-go",
		"golang.org/x/sys":                 "golang/sys",
		"golang.org/x/net":                 "golang/net",
		"golang.org/x/sync":                "golang/sync",
		"golang.org/x/crypto":              "golang/crypto",
		"golang.org/x/text":                "golang/text",
		"golang.org/x/tools":               "golang/tools",
		"golang.org/x/mod":                 "golang/mod",
		"golang.org/x/oauth2":              "golang/oauth2",
		"golang.org/x/time":                "golang/time",
		"golang.org/x/exp":                 "golang/exp",
		"gopkg.in/yaml.v3":                 "go-yaml/yaml",
		"gopkg.in/yaml.v2":                 "go-yaml/yaml",
		"go.uber.org/zap":                  "uber-go/zap",
		"go.uber.org/atomic":               "uber-go/atomic",
		"go.uber.org/multierr":             "uber-go/multierr",
		"go.uber.org/fx":                   "uber-go/fx",
		"k8s.io/apimachinery":              "kubernetes/apimachinery",
		"k8s.io/client-go":                 "kubernetes/client-go",
		"k8s.io/api":                       "kubernetes/api",
		"sigs.k8s.io/yaml":                 "kubernetes-sigs/yaml",
		"go.etcd.io/bbolt":                 "etcd-io/bbolt",
		"go.opentelemetry.io/otel":         "open-telemetry/opentelemetry-go",
		"gorm.io/gorm":                     "go-gorm/gorm",
		"entgo.io/ent":                     "ent/ent",
		"go.mongodb.org/mongo-driver":      "mongodb/mongo-driver",
		"go.mongodb.org/mongo-driver/v2":   "mongodb/mongo-driver",
		"connectrpc.com/connect":           "connectrpc/connect-go",
		"filippo.io/edwards25519":          "FiloSottile/edwards25519",
	},
	EcosystemNPM: {
		"react":                 "facebook/react",
		"react-dom":             "facebook/react",
		"next":                  "vercel/next.js",
		"typescript":            "microsoft/TypeScript",
		"zod":                   "colinhacks/zod",
		"vite":                  "vitejs/vite",
		"express":               "expressjs/express",
		"vue":                   "vuejs/core",
		"svelte":                "sveltejs/svelte",
		"tailwindcss":           "tailwindlabs/tailwindcss",
		"eslint":                "eslint/eslint",
		"prettier":              "prettier/prettier",
		"axios":                 "axios/axios",
		"lodash":                "lodash/lodash",
		"webpack":               "webpack/webpack",
		"esbuild":               "evanw/esbuild",
		"vitest":                "vitest-dev/vitest",
		"jest":                  "jestjs/jest",
		"prisma":                "prisma/prisma",
		"@prisma/client":        "prisma/prisma",
		"drizzle-orm":           "drizzle-team/drizzle-orm",
		"hono":                  "honojs/hono",
		"fastify":               "fastify/fastify",
		"@trpc/server":          "trpc/trpc",
		"@trpc/client":          "trpc/trpc",
		"rxjs":                  "ReactiveX/rxjs",
		"dayjs":                 "iamkun/dayjs",
		"date-fns":              "date-fns/date-fns",
		"chalk":                 "chalk/chalk",
		"commander":             "tj/commander.js",
		"yargs":                 "yargs/yargs",
		"playwright":            "microsoft/playwright",
		"@playwright/test":      "microsoft/playwright",
		"three":                 "mrdoob/three.js",
		"d3":                    "d3/d3",
		"@tanstack/react-query": "TanStack/query",
		"zustand":               "pmndrs/zustand",
		"redux":                 "reduxjs/redux",
		"@reduxjs/toolkit":      "reduxjs/redux-toolkit",
		"next-auth":             "nextauthjs/next-auth",
		"openai":                "openai/openai-node",
		"@anthropic-ai/sdk":     "anthropics/anthropic-sdk-typescript",
	},
	EcosystemCargo: {
		"tokio":              "tokio-rs/tokio",
		"serde":              "serde-rs/serde",
		"serde_json":         "serde-rs/json",
		"clap":               "clap-rs/clap",
		"axum":               "tokio-rs/axum",
		"hyper":              "hyperium/hyper",
		"reqwest":            "seanmonstar/reqwest",
		"actix-web":          "actix/actix-web",
		"rocket":             "rwf2/Rocket",
		"anyhow":             "dtolnay/anyhow",
		"thiserror":          "dtolnay/thiserror",
		"tracing":            "tokio-rs/tracing",
		"tracing-subscriber": "tokio-rs/tracing",
		"rand":               "rust-random/rand",
		"regex":              "rust-lang/regex",
		"chrono":             "chronotope/chrono",
		"uuid":               "uuid-rs/uuid",
		"sqlx":               "launchbadge/sqlx",
		"diesel":             "diesel-rs/diesel",
		"rayon":              "rayon-rs/rayon",
		"futures":            "rust-lang/futures-rs",
		"bytes":              "tokio-rs/bytes",
		"tonic":              "hyperium/tonic",
		"prost":              "tokio-rs/prost",
		"tower":              "tower-rs/tower",
		"log":                "rust-lang/log",
		"syn":                "dtolnay/syn",
		"quote":              "dtolnay/quote",
		"proc-macro2":        "dtolnay/proc-macro2",
		"itertools":          "rust-itertools/itertools",
		"once_cell":          "matklad/once_cell",
		"dashmap":            "xacrimon/dashmap",
		"crossbeam":          "crossbeam-rs/crossbeam",
		"nix":                "nix-rust/nix",
		"libc":               "rust-lang/libc",
		"url":                "servo/rust-url",
		"toml":               "toml-rs/toml",
		"rusqlite":           "rusqlite/rusqlite",
		"wasm-bindgen":       "rustwasm/wasm-bindgen",
	},
	EcosystemPyPI: {
		"fastapi":       "fastapi/fastapi",
		"pydantic":      "pydantic/pydantic",
		"pydantic-core": "pydantic/pydantic-core",
		"pytest":        "pytest-dev/pytest",
		"requests":      "psf/requests",
		"numpy":         "numpy/numpy",
		"torch":         "pytorch/pytorch",
		"pytorch":       "pytorch/pytorch",
		"django":        "django/django",
		"flask":         "pallets/flask",
		"starlette":     "encode/starlette",
		"uvicorn":       "encode/uvicorn",
		"httpx":         "encode/httpx",
		"sqlalchemy":    "sqlalchemy/sqlalchemy",
		"alembic":       "sqlalchemy/alembic",
		"celery":        "celery/celery",
		"pandas":        "pandas-dev/pandas",
		"scipy":         "scipy/scipy",
		"scikit-learn":  "scikit-learn/scikit-learn",
		"transformers":  "huggingface/transformers",
		"diffusers":     "huggingface/diffusers",
		"langchain":     "langchain-ai/langchain",
		"openai":        "openai/openai-python",
		"anthropic":     "anthropics/anthropic-sdk-python",
		"aiohttp":       "aio-libs/aiohttp",
		"click":         "pallets/click",
		"typer":         "fastapi/typer",
		"rich":          "Textualize/rich",
		"ruff":          "astral-sh/ruff",
		"mypy":          "python/mypy",
		"boto3":         "boto/boto3",
		"pillow":        "python-pillow/Pillow",
		"pyyaml":        "yaml/pyyaml",
		"cryptography":  "pyca/cryptography",
		"redis":         "redis/redis-py",
		"psycopg":       "psycopg/psycopg",
		"gunicorn":      "benoitc/gunicorn",
		"jinja2":        "pallets/jinja",
	},
}
