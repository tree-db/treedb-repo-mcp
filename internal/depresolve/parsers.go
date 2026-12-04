package depresolve

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/buger/jsonparser"
)

type rawDep struct {
	Ecosystem    string
	Name         string
	Version      string
	RawVersion   string
	SourceURL    string
	GitSource    bool
	GitTag       string
	GitRef       string
	LockfilePath string
	Direct       bool
}

// Resolve scans opts.Dir for supported lockfiles and manifests (read-only,
// bounded to MaxLockfileBytes per file), parses pinned dependency versions,
// maps packages to GitHub <owner>/<repo>, and generates deterministic release
// tag candidates.
func Resolve(opts ResolveOptions) (ResolveResult, error) {
	ecoFilter, err := NormalizeEcosystem(opts.Ecosystem)
	if err != nil {
		return ResolveResult{}, err
	}
	for k, v := range opts.MapOverrides {
		if strings.TrimSpace(k) == "" {
			return ResolveResult{}, fmt.Errorf("depresolve: empty package name in --map override")
		}
		if _, err := ValidateGitHubRepo(v); err != nil {
			return ResolveResult{}, fmt.Errorf("depresolve: invalid --map override for %q: %w", k, err)
		}
	}

	dir := strings.TrimSpace(opts.Dir)
	if dir == "" {
		dir = "."
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return ResolveResult{}, fmt.Errorf("depresolve: resolve dir %q: %w", dir, err)
	}
	fi, err := os.Stat(absDir)
	if err != nil {
		return ResolveResult{}, fmt.Errorf("depresolve: stat dir %q: %w", absDir, err)
	}
	if !fi.IsDir() {
		return ResolveResult{}, fmt.Errorf("depresolve: %q is not a directory", absDir)
	}

	var lockfiles []string
	var rawDeps []rawDep

	wantEco := func(eco string) bool {
		return ecoFilter == "" || ecoFilter == eco
	}

	if wantEco(EcosystemGo) {
		p := filepath.Join(absDir, "go.mod")
		if fileExists(p) {
			deps, err := ParseGoModFile(p)
			if err != nil {
				return ResolveResult{}, err
			}
			lockfiles = append(lockfiles, p)
			rawDeps = append(rawDeps, deps...)
		}
	}

	if wantEco(EcosystemNPM) {
		pkgJSONPath := filepath.Join(absDir, "package.json")
		var directNPM map[string]bool
		if fileExists(pkgJSONPath) {
			if directSet, err := parsePackageJSONDirectNames(pkgJSONPath); err == nil {
				directNPM = directSet
			}
		}

		foundLock := false
		for _, cand := range []struct {
			name   string
			parser func(string) ([]rawDep, error)
		}{
			{"package-lock.json", ParsePackageLockFile},
			{"pnpm-lock.yaml", ParsePnpmLockFile},
			{"yarn.lock", ParseYarnLockFile},
		} {
			p := filepath.Join(absDir, cand.name)
			if !fileExists(p) {
				continue
			}
			deps, err := cand.parser(p)
			if err != nil {
				return ResolveResult{}, err
			}
			if len(directNPM) > 0 {
				for i := range deps {
					if directNPM[deps[i].Name] {
						deps[i].Direct = true
					}
				}
			}
			lockfiles = append(lockfiles, p)
			rawDeps = append(rawDeps, deps...)
			foundLock = true
		}
		if !foundLock && fileExists(pkgJSONPath) {
			deps, err := ParsePackageJSONFile(pkgJSONPath)
			if err != nil {
				return ResolveResult{}, err
			}
			lockfiles = append(lockfiles, pkgJSONPath)
			rawDeps = append(rawDeps, deps...)
		}
	}

	if wantEco(EcosystemCargo) {
		cargoToml := filepath.Join(absDir, "Cargo.toml")
		cargoLock := filepath.Join(absDir, "Cargo.lock")
		if fileExists(cargoLock) {
			deps, err := ParseCargoLockFile(cargoLock)
			if err != nil {
				return ResolveResult{}, err
			}
			var directCargo map[string]bool
			var rootPkg string
			if fileExists(cargoToml) {
				directCargo, rootPkg = parseCargoTomlMetadata(cargoToml)
			}
			filtered := deps[:0]
			for _, d := range deps {
				// Skip the workspace/root crate itself when it has no external source.
				if rootPkg != "" && d.Name == rootPkg && d.SourceURL == "" {
					continue
				}
				// In Cargo.lock, any remaining package with no source field is a
				// local/path crate; mark it as local so it never maps to registry upstream.
				if strings.TrimSpace(d.SourceURL) == "" {
					d.SourceURL = "file:local"
					d.GitSource = true
					d.GitTag = ""
					d.GitRef = "local"
				}
				if directCargo[d.Name] {
					d.Direct = true
				}
				filtered = append(filtered, d)
			}
			deps = filtered
			lockfiles = append(lockfiles, cargoLock)
			rawDeps = append(rawDeps, deps...)
		} else if fileExists(cargoToml) {
			deps, err := ParseCargoTomlFile(cargoToml)
			if err != nil {
				return ResolveResult{}, err
			}
			lockfiles = append(lockfiles, cargoToml)
			rawDeps = append(rawDeps, deps...)
		}
	}

	if wantEco(EcosystemPyPI) {
		pyproject := filepath.Join(absDir, "pyproject.toml")
		var directPy map[string]bool
		if fileExists(pyproject) {
			directPy = parsePyProjectDirectNames(pyproject)
		}

		foundLock := false
		for _, cand := range []struct {
			name   string
			parser func(string) ([]rawDep, error)
		}{
			{"uv.lock", ParseUVLockFile},
			{"poetry.lock", ParsePoetryLockFile},
		} {
			p := filepath.Join(absDir, cand.name)
			if !fileExists(p) {
				continue
			}
			deps, err := cand.parser(p)
			if err != nil {
				return ResolveResult{}, err
			}
			if len(directPy) > 0 {
				for i := range deps {
					if directPy[normalizePyPIName(deps[i].Name)] {
						deps[i].Direct = true
					}
				}
			}
			lockfiles = append(lockfiles, p)
			rawDeps = append(rawDeps, deps...)
			foundLock = true
		}

		if !foundLock {
			if fileExists(pyproject) {
				deps, err := ParsePyProjectTomlFile(pyproject)
				if err != nil {
					return ResolveResult{}, err
				}
				lockfiles = append(lockfiles, pyproject)
				rawDeps = append(rawDeps, deps...)
			}
			reqTxt := filepath.Join(absDir, "requirements.txt")
			if fileExists(reqTxt) {
				deps, err := ParseRequirementsTxtFile(reqTxt)
				if err != nil {
					return ResolveResult{}, err
				}
				lockfiles = append(lockfiles, reqTxt)
				rawDeps = append(rawDeps, deps...)
			}
		}
	}

	// Deduplicate by (ecosystem, normalized name, version, source URL) so distinct
	// locked versions (e.g. Cargo rand 0.8.5 and 0.9.0, nested npm packages) are
	// all preserved for version-aware search.
	type depKey struct {
		eco     string
		name    string
		version string
		source  string
	}
	dedup := make(map[depKey]rawDep, len(rawDeps))
	for _, rd := range rawDeps {
		name := strings.TrimSpace(rd.Name)
		if name == "" {
			continue
		}
		rd.Name = name
		normName := strings.ToLower(name)
		if rd.Ecosystem == EcosystemPyPI {
			normName = normalizePyPIName(name)
		}
		k := depKey{
			eco:     rd.Ecosystem,
			name:    normName,
			version: strings.TrimSpace(rd.Version),
			source:  strings.TrimSpace(rd.SourceURL),
		}
		if prev, exists := dedup[k]; exists {
			if rd.Direct {
				prev.Direct = true
			}
			dedup[k] = prev
			continue
		}
		dedup[k] = rd
	}

	resolved := make([]Dependency, 0, len(dedup))
	for _, rd := range dedup {
		ghRepo, resolvedBy := ResolveGitHubRepo(rd.Ecosystem, rd.Name, rd.SourceURL, opts.MapOverrides)
		tagSource := rd.Name
		if strings.TrimSpace(rd.SourceURL) != "" && rd.Ecosystem == EcosystemGo {
			tagSource = rd.SourceURL
		}
		var tags []string
		if rd.GitSource {
			if gt := strings.TrimSpace(rd.GitTag); gt != "" {
				bare := strings.TrimPrefix(gt, "v")
				if len(bare) > 0 && bare[0] >= '0' && bare[0] <= '9' {
					tags = CandidateTags(rd.Ecosystem, tagSource, gt)
				} else if ValidateTag(gt) == nil {
					tags = []string{gt}
				}
			}
		} else {
			tags = CandidateTags(rd.Ecosystem, tagSource, rd.Version)
		}
		rawVer := rd.RawVersion
		if rd.GitSource && strings.TrimSpace(rawVer) == "" {
			if strings.TrimSpace(rd.GitRef) != "" {
				rawVer = strings.TrimSpace(rd.GitRef)
			} else if strings.TrimSpace(rd.GitTag) != "" {
				rawVer = strings.TrimSpace(rd.GitTag)
			} else {
				rawVer = "git"
			}
		}
		resolved = append(resolved, Dependency{
			Ecosystem:     rd.Ecosystem,
			Name:          rd.Name,
			Version:       rd.Version,
			RawVersion:    rawVer,
			GitHubRepo:    ghRepo,
			CandidateTags: tags,
			LockfilePath:      rd.LockfilePath,
			Direct:            rd.Direct,
			ResolvedBy:        resolvedBy,
			HasExplicitSource: isExplicitDependencySource(rd),
		})
	}

	if pkg := strings.TrimSpace(opts.Package); pkg != "" {
		resolved = filterByPackage(resolved, pkg)
	}

	sort.Slice(resolved, func(i, j int) bool {
		if resolved[i].Ecosystem != resolved[j].Ecosystem {
			return resolved[i].Ecosystem < resolved[j].Ecosystem
		}
		if resolved[i].Direct != resolved[j].Direct {
			return resolved[i].Direct
		}
		if resolved[i].Name != resolved[j].Name {
			return resolved[i].Name < resolved[j].Name
		}
		return resolved[i].Version < resolved[j].Version
	})

	return ResolveResult{
		Dir:          absDir,
		Lockfiles:    lockfiles,
		Dependencies: resolved,
	}, nil
}

func filterByPackage(deps []Dependency, pkg string) []Dependency {
	want := strings.TrimSpace(pkg)
	wantLower := strings.ToLower(want)
	wantPy := normalizePyPIName(want)

	var exact []Dependency
	var fuzzy []Dependency
	for _, d := range deps {
		if d.Name == want || strings.EqualFold(d.Name, want) || (d.Ecosystem == EcosystemPyPI && normalizePyPIName(d.Name) == wantPy) {
			exact = append(exact, d)
			continue
		}
		if d.GitHubRepo != "" && strings.EqualFold(d.GitHubRepo, want) {
			fuzzy = append(fuzzy, d)
			continue
		}
		if d.Ecosystem == EcosystemGo {
			// Allow matching Go modules by repo suffix or final non-vN path segment
			// (e.g. "cobra" matches "github.com/spf13/cobra", "chi" matches "github.com/go-chi/chi/v5").
			segs := strings.Split(strings.ToLower(d.Name), "/")
			for len(segs) > 0 && isGoMajorVersionSegment(segs[len(segs)-1]) {
				segs = segs[:len(segs)-1]
			}
			if len(segs) > 0 && segs[len(segs)-1] == wantLower {
				fuzzy = append(fuzzy, d)
			}
		}
	}
	if len(exact) > 0 {
		return exact
	}
	return fuzzy
}

func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = MaxLockfileBytes
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("depresolve: open %q: %w", path, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("depresolve: read %q: %w", path, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("depresolve: %q exceeds maximum lockfile size of %d bytes", path, maxBytes)
	}
	return data, nil
}

// --- Go: go.mod ---

// ParseGoModFile parses a go.mod file (bounded to MaxLockfileBytes).
func ParseGoModFile(path string) ([]rawDep, error) {
	data, err := readBoundedFile(path, MaxLockfileBytes)
	if err != nil {
		return nil, err
	}
	return parseGoMod(data, path), nil
}

func parseGoMod(data []byte, path string) []rawDep {
	type goReplace struct {
		oldVer string
		newMod string
		newVer string
	}
	var deps []rawDep
	replaces := make(map[string][]goReplace)

	inRequire := false
	inReplace := false

	parseRequireLine := func(line string) {
		indirect := false
		if idx := strings.Index(line, "//"); idx >= 0 {
			comment := strings.ToLower(line[idx+2:])
			if strings.Contains(comment, "indirect") {
				indirect = true
			}
			line = line[:idx]
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return
		}
		mod := unquoteSimple(fields[0])
		ver := unquoteSimple(fields[1])
		if mod == "" || ver == "" {
			return
		}
		normVer := strings.TrimSuffix(ver, "+incompatible")
		deps = append(deps, rawDep{
			Ecosystem:    EcosystemGo,
			Name:         mod,
			Version:      normVer,
			RawVersion:   ver,
			LockfilePath: path,
			Direct:       !indirect,
		})
	}

	parseReplaceLine := func(line string) {
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		left, right, ok := strings.Cut(line, "=>")
		if !ok {
			return
		}
		lf := strings.Fields(left)
		rf := strings.Fields(right)
		if len(lf) == 0 || len(rf) == 0 {
			return
		}
		oldMod := unquoteSimple(lf[0])
		oldVer := ""
		if len(lf) >= 2 {
			oldVer = unquoteSimple(lf[1])
		}
		newMod := unquoteSimple(rf[0])
		newVer := ""
		if len(rf) >= 2 {
			newVer = unquoteSimple(rf[1])
		}
		replaces[oldMod] = append(replaces[oldMod], goReplace{
			oldVer: oldVer,
			newMod: newMod,
			newVer: newVer,
		})
	}

	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		raw := strings.TrimSpace(sc.Text())
		if raw == "" || strings.HasPrefix(raw, "//") {
			continue
		}
		if inRequire {
			if raw == ")" || strings.HasPrefix(raw, ")") {
				inRequire = false
				continue
			}
			parseRequireLine(raw)
			continue
		}
		if inReplace {
			if raw == ")" || strings.HasPrefix(raw, ")") {
				inReplace = false
				continue
			}
			parseReplaceLine(raw)
			continue
		}

		if strings.HasPrefix(raw, "require") && (len(raw) == 7 || raw[7] == ' ' || raw[7] == '\t' || raw[7] == '(') {
			rest := strings.TrimSpace(raw[7:])
			if strings.HasPrefix(rest, "(") {
				if !strings.Contains(rest, ")") {
					inRequire = true
				}
				continue
			}
			parseRequireLine(rest)
			continue
		}
		if strings.HasPrefix(raw, "replace") && (len(raw) == 7 || raw[7] == ' ' || raw[7] == '\t' || raw[7] == '(') {
			rest := strings.TrimSpace(raw[7:])
			if strings.HasPrefix(rest, "(") {
				if !strings.Contains(rest, ")") {
					inReplace = true
				}
				continue
			}
			parseReplaceLine(rest)
			continue
		}
	}

	// Apply replace directives where replacement points to a remote module+version.
	for i := range deps {
		rlist, ok := replaces[deps[i].Name]
		if !ok {
			continue
		}
		var matched *goReplace
		for j := range rlist {
			if rlist[j].oldVer != "" && rlist[j].oldVer == deps[i].RawVersion {
				matched = &rlist[j]
				break
			}
			if rlist[j].oldVer == "" && matched == nil {
				matched = &rlist[j]
			}
		}
		if matched == nil {
			continue
		}
		// Local filesystem replacement (e.g. ./foo or ../foo): preserve local
		// replacement path and mark as non-release so Resolve never advertises
		// the unpatched upstream release as an exact match.
		if strings.HasPrefix(matched.newMod, ".") || strings.HasPrefix(matched.newMod, "/") {
			deps[i].SourceURL = matched.newMod
			deps[i].GitSource = true
			deps[i].GitTag = ""
			deps[i].GitRef = matched.newMod
			continue
		}
		if matched.newVer != "" {
			deps[i].RawVersion = matched.newVer
			deps[i].Version = strings.TrimSuffix(matched.newVer, "+incompatible")
		}
		if matched.newMod != "" && matched.newMod != deps[i].Name {
			deps[i].SourceURL = matched.newMod
		}
	}

	return deps
}

// --- npm / JS / TS: package-lock.json, pnpm-lock.yaml, yarn.lock, package.json ---

// ParsePackageLockFile parses an npm package-lock.json (v1, v2, or v3) via buger/jsonparser.
func ParsePackageLockFile(path string) ([]rawDep, error) {
	data, err := readBoundedFile(path, MaxLockfileBytes)
	if err != nil {
		return nil, err
	}
	return parsePackageLock(data, path)
}

func parsePackageLock(data []byte, path string) ([]rawDep, error) {
	var deps []rawDep
	directNames := make(map[string]bool)

	// v2/v3: "packages" object.
	if pkgsVal, dt, _, err := jsonparser.Get(data, "packages"); err == nil && dt == jsonparser.Object {
		// Read root "" entry to determine direct dependencies.
		if rootVal, rdt, _, rErr := jsonparser.Get(pkgsVal, ""); rErr == nil && rdt == jsonparser.Object {
			for _, sec := range []string{"dependencies", "devDependencies", "optionalDependencies", "peerDependencies"} {
				if secVal, sdt, _, sErr := jsonparser.Get(rootVal, sec); sErr == nil && sdt == jsonparser.Object {
					_ = jsonparser.ObjectEach(secVal, func(k, _ []byte, _ jsonparser.ValueType, _ int) error {
						directNames[string(k)] = true
						return nil
					})
				}
			}
		}

		err := jsonparser.ObjectEach(pkgsVal, func(key, value []byte, valType jsonparser.ValueType, _ int) error {
			if valType != jsonparser.Object {
				return nil
			}
			k := string(key)
			if k == "" {
				return nil
			}
			ver, err := jsonparser.GetString(value, "version")
			if err != nil || strings.TrimSpace(ver) == "" {
				return nil
			}
			name := ""
			if explicitName, nErr := jsonparser.GetString(value, "name"); nErr == nil && strings.TrimSpace(explicitName) != "" {
				name = strings.TrimSpace(explicitName)
			} else if idx := strings.LastIndex(k, "node_modules/"); idx >= 0 {
				name = k[idx+len("node_modules/"):]
			} else {
				name = k
			}
			resolvedURL, _ := jsonparser.GetString(value, "resolved")
			srcURL := strings.TrimSpace(resolvedURL)
			isGit := strings.HasPrefix(srcURL, "git+") || strings.HasPrefix(srcURL, "git://") || strings.HasPrefix(srcURL, "github:")
			var gTag, gRef string
			if isGit {
				gTag, gRef = parseGitSourceRef(srcURL)
			}
			deps = append(deps, rawDep{
				Ecosystem:    EcosystemNPM,
				Name:         name,
				Version:      strings.TrimSpace(ver),
				RawVersion:   strings.TrimSpace(ver),
				SourceURL:    srcURL,
				GitSource:    isGit,
				GitTag:       gTag,
				GitRef:       gRef,
				LockfilePath: path,
				Direct:       directNames[name],
			})
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("depresolve: parse package-lock.json packages: %w", err)
		}
		if len(deps) > 0 {
			return deps, nil
		}
	}

	// v1 fallback: recursive "dependencies" object.
	if depsVal, dt, _, err := jsonparser.Get(data, "dependencies"); err == nil && dt == jsonparser.Object {
		var walk func(obj []byte, depth int) error
		walk = func(obj []byte, depth int) error {
			if depth > 32 {
				return nil
			}
			return jsonparser.ObjectEach(obj, func(key, value []byte, valType jsonparser.ValueType, _ int) error {
				if valType != jsonparser.Object {
					return nil
				}
				name := string(key)
				ver, _ := jsonparser.GetString(value, "version")
				resolvedURL, _ := jsonparser.GetString(value, "resolved")
				srcURL := strings.TrimSpace(resolvedURL)
				isGit := strings.HasPrefix(srcURL, "git+") || strings.HasPrefix(srcURL, "git://") || strings.HasPrefix(srcURL, "github:")
				var gTag, gRef string
				if isGit {
					gTag, gRef = parseGitSourceRef(srcURL)
				}
				if strings.TrimSpace(ver) != "" {
					deps = append(deps, rawDep{
						Ecosystem:    EcosystemNPM,
						Name:         name,
						Version:      strings.TrimSpace(ver),
						RawVersion:   strings.TrimSpace(ver),
						SourceURL:    srcURL,
						GitSource:    isGit,
						GitTag:       gTag,
						GitRef:       gRef,
						LockfilePath: path,
						Direct:       depth == 0,
					})
				}
				if sub, sdt, _, sErr := jsonparser.Get(value, "dependencies"); sErr == nil && sdt == jsonparser.Object {
					if wErr := walk(sub, depth+1); wErr != nil {
						return wErr
					}
				}
				return nil
			})
		}
		if err := walk(depsVal, 0); err != nil {
			return nil, fmt.Errorf("depresolve: parse package-lock.json dependencies: %w", err)
		}
	}

	return deps, nil
}

// ParsePnpmLockFile parses a pnpm-lock.yaml (v6 or v9) file.
func ParsePnpmLockFile(path string) ([]rawDep, error) {
	data, err := readBoundedFile(path, MaxLockfileBytes)
	if err != nil {
		return nil, err
	}
	return parsePnpmLock(data, path), nil
}

func parsePnpmLock(data []byte, path string) []rawDep {
	var deps []rawDep
	directNames := make(map[string]bool)

	section := ""
	subSection := ""
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		raw := sc.Text()
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := countLeadingSpaces(raw)
		if indent == 0 {
			key := strings.TrimSuffix(trimmed, ":")
			section = unquoteSimple(key)
			subSection = ""
			continue
		}

		// Track direct dependency names from top-level dependencies/devDependencies or importers.
		if section == "dependencies" || section == "devDependencies" || section == "optionalDependencies" {
			if indent == 2 && strings.Contains(trimmed, ":") {
				k, _, _ := strings.Cut(trimmed, ":")
				directNames[unquoteSimple(strings.TrimSpace(k))] = true
			}
			continue
		}
		if section == "importers" {
			if indent == 4 {
				subSection = unquoteSimple(strings.TrimSuffix(trimmed, ":"))
				continue
			}
			if indent == 6 && (subSection == "dependencies" || subSection == "devDependencies" || subSection == "optionalDependencies") {
				k, _, _ := strings.Cut(trimmed, ":")
				directNames[unquoteSimple(strings.TrimSpace(k))] = true
			}
			continue
		}

		if (section == "packages" || section == "snapshots") && indent == 2 {
			// Package entry key: e.g. "/react@18.3.1:", "react@18.3.1:", "'@types/node@20.11.0':"
			keyPart := trimmed
			if strings.HasSuffix(keyPart, ":") {
				keyPart = strings.TrimSuffix(keyPart, ":")
			} else if idx := strings.Index(keyPart, ": "); idx >= 0 {
				keyPart = keyPart[:idx]
			}
			keyPart = unquoteSimple(strings.TrimSpace(keyPart))
			name, ver := parsePnpmPackageKey(keyPart)
			if name != "" && ver != "" {
				deps = append(deps, rawDep{
					Ecosystem:    EcosystemNPM,
					Name:         name,
					Version:      ver,
					RawVersion:   ver,
					LockfilePath: path,
					Direct:       directNames[name],
				})
			}
		}
	}

	for i := range deps {
		if directNames[deps[i].Name] {
			deps[i].Direct = true
		}
	}
	return deps
}

func parsePnpmPackageKey(key string) (string, string) {
	s := strings.TrimPrefix(strings.TrimSpace(key), "/")
	if s == "" {
		return "", ""
	}
	// Strip peer dependency suffix "(...)" or "_..." attached to version.
	if idx := strings.IndexByte(s, '('); idx > 0 {
		s = s[:idx]
	}
	// Handle scoped "@scope/pkg@1.2.3" or "@scope/pkg/1.2.3" (older pnpm v5).
	searchStart := 0
	if strings.HasPrefix(s, "@") {
		searchStart = 1
	}
	if atIdx := strings.IndexByte(s[searchStart:], '@'); atIdx >= 0 {
		split := searchStart + atIdx
		name := s[:split]
		ver := s[split+1:]
		if uIdx := strings.IndexByte(ver, '_'); uIdx > 0 {
			ver = ver[:uIdx]
		}
		return strings.TrimSpace(name), strings.TrimSpace(ver)
	}
	// Legacy pnpm v5 format: "/@scope/pkg/1.2.3" or "/pkg/1.2.3"
	parts := strings.Split(s, "/")
	if strings.HasPrefix(s, "@") && len(parts) >= 3 {
		ver := parts[2]
		if uIdx := strings.IndexByte(ver, '_'); uIdx > 0 {
			ver = ver[:uIdx]
		}
		return parts[0] + "/" + parts[1], strings.TrimSpace(ver)
	}
	if !strings.HasPrefix(s, "@") && len(parts) >= 2 {
		ver := parts[1]
		if uIdx := strings.IndexByte(ver, '_'); uIdx > 0 {
			ver = ver[:uIdx]
		}
		return parts[0], strings.TrimSpace(ver)
	}
	return "", ""
}

// ParseYarnLockFile parses both Yarn v1 and Yarn Berry (v2+) yarn.lock files.
func ParseYarnLockFile(path string) ([]rawDep, error) {
	data, err := readBoundedFile(path, MaxLockfileBytes)
	if err != nil {
		return nil, err
	}
	return parseYarnLock(data, path), nil
}

func parseYarnLock(data []byte, path string) []rawDep {
	var deps []rawDep
	var curName string
	var curVer string
	var curResolved string

	flush := func() {
		if curName != "" && curVer != "" {
			srcURL := strings.TrimSpace(curResolved)
			isGit := strings.HasPrefix(srcURL, "git+") || strings.HasPrefix(srcURL, "git://") || strings.HasPrefix(srcURL, "github:")
			var gTag, gRef string
			if isGit {
				gTag, gRef = parseGitSourceRef(srcURL)
			}
			deps = append(deps, rawDep{
				Ecosystem:    EcosystemNPM,
				Name:         curName,
				Version:      curVer,
				RawVersion:   curVer,
				SourceURL:    srcURL,
				GitSource:    isGit,
				GitTag:       gTag,
				GitRef:       gRef,
				LockfilePath: path,
			})
		}
		curName = ""
		curVer = ""
		curResolved = ""
	}

	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		raw := sc.Text()
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := countLeadingSpaces(raw)
		if indent == 0 && strings.HasSuffix(trimmed, ":") {
			flush()
			header := unquoteSimple(strings.TrimSuffix(trimmed, ":"))
			if header == "__metadata" {
				curName = ""
				continue
			}
			// Take first descriptor before comma (e.g. `"react@^18.2.0, react@^18.3.0"` or `"react@^18.2.0", "react@^18.3.0"`).
			firstDesc := header
			if commaIdx := strings.IndexByte(firstDesc, ','); commaIdx >= 0 {
				firstDesc = firstDesc[:commaIdx]
			}
			firstDesc = unquoteSimple(strings.TrimSpace(firstDesc))
			curName = parseYarnDescriptorName(firstDesc)
			continue
		}
		if curName == "" {
			continue
		}
		// Only parse top-level fields of the Yarn entry (2-space indent in both
		// Yarn v1 and Berry), ignoring nested dependency blocks (indent >= 4)
		// that may themselves contain a package named "version".
		if indent != 2 {
			continue
		}
		// Yarn v1: `  version "18.3.1"`
		// Yarn Berry: `  version: 18.3.1`
		if strings.HasPrefix(trimmed, "version:") {
			curVer = unquoteSimple(strings.TrimSpace(strings.TrimPrefix(trimmed, "version:")))
		} else if strings.HasPrefix(trimmed, "version ") {
			curVer = unquoteSimple(strings.TrimSpace(strings.TrimPrefix(trimmed, "version ")))
		} else if strings.HasPrefix(trimmed, "resolved ") {
			curResolved = unquoteSimple(strings.TrimSpace(strings.TrimPrefix(trimmed, "resolved ")))
		} else if strings.HasPrefix(trimmed, "resolution:") {
			curResolved = unquoteSimple(strings.TrimSpace(strings.TrimPrefix(trimmed, "resolution:")))
		}
	}
	flush()
	return deps
}

func parseYarnDescriptorName(desc string) string {
	s := strings.TrimSpace(desc)
	if s == "" {
		return ""
	}
	searchStart := 0
	if strings.HasPrefix(s, "@") {
		searchStart = 1
	}
	if atIdx := strings.IndexByte(s[searchStart:], '@'); atIdx >= 0 {
		return strings.TrimSpace(s[:searchStart+atIdx])
	}
	return s
}


func parsePackageJSONDirectNames(path string) (map[string]bool, error) {
	data, err := readBoundedFile(path, MaxLockfileBytes)
	if err != nil {
		return nil, err
	}
	direct := make(map[string]bool)
	for _, sec := range []string{"dependencies", "devDependencies", "optionalDependencies", "peerDependencies"} {
		if secVal, dt, _, sErr := jsonparser.Get(data, sec); sErr == nil && dt == jsonparser.Object {
			_ = jsonparser.ObjectEach(secVal, func(k, _ []byte, _ jsonparser.ValueType, _ int) error {
				direct[string(k)] = true
				return nil
			})
		}
	}
	return direct, nil
}

// ParsePackageJSONFile parses package.json as a fallback when no npm/pnpm/yarn
// lockfile is present.
func ParsePackageJSONFile(path string) ([]rawDep, error) {
	data, err := readBoundedFile(path, MaxLockfileBytes)
	if err != nil {
		return nil, err
	}
	var deps []rawDep
	for _, sec := range []string{"dependencies", "devDependencies", "optionalDependencies", "peerDependencies"} {
		secVal, dt, _, sErr := jsonparser.Get(data, sec)
		if sErr != nil || dt != jsonparser.Object {
			continue
		}
		_ = jsonparser.ObjectEach(secVal, func(k, v []byte, vt jsonparser.ValueType, _ int) error {
			if vt != jsonparser.String {
				return nil
			}
			rawVer := strings.TrimSpace(string(v))
			cleanVer := cleanSemverRange(rawVer)
			srcURL := ""
			if strings.Contains(strings.ToLower(rawVer), "github") {
				srcURL = rawVer
			}
			deps = append(deps, rawDep{
				Ecosystem:    EcosystemNPM,
				Name:         string(k),
				Version:      cleanVer,
				RawVersion:   rawVer,
				SourceURL:    srcURL,
				LockfilePath: path,
				Direct:       true,
			})
			return nil
		})
	}
	return deps, nil
}

// --- Rust: Cargo.lock, Cargo.toml ---

// ParseCargoLockFile parses a Cargo.lock file ([[package]] blocks).
func ParseCargoLockFile(path string) ([]rawDep, error) {
	data, err := readBoundedFile(path, MaxLockfileBytes)
	if err != nil {
		return nil, err
	}
	return parseTOMLPackageLock(data, EcosystemCargo, path), nil
}

// parseTOMLPackageLock parses [[package]] blocks shared by Cargo.lock, uv.lock,
// and poetry.lock.
func parseTOMLPackageLock(data []byte, ecosystem, path string) []rawDep {
	var deps []rawDep
	inPkg := false
	inPkgSource := false
	inPkgNested := false
	var curName, curVer, curSrc, curGitRef, curGitTag string
	var curIsGit bool

	flush := func() {
		if inPkg && curName != "" && curVer != "" {
			if curIsGit && curGitTag == "" && curSrc != "" {
				gTag, gRef := parseGitSourceRef(curSrc)
				if gTag != "" {
					curGitTag = gTag
				}
				if curGitRef == "" && gRef != "" {
					curGitRef = gRef
				}
			}
			deps = append(deps, rawDep{
				Ecosystem:    ecosystem,
				Name:         curName,
				Version:      curVer,
				RawVersion:   curVer,
				SourceURL:    curSrc,
				GitSource:    curIsGit,
				GitTag:       curGitTag,
				GitRef:       curGitRef,
				LockfilePath: path,
			})
		}
		curName = ""
		curVer = ""
		curSrc = ""
		curGitRef = ""
		curGitTag = ""
		curIsGit = false
	}

	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(stripTOMLComment(sc.Text()))
		if line == "" {
			continue
		}
		if line == "[[package]]" {
			flush()
			inPkg = true
			inPkgSource = false
			inPkgNested = false
			continue
		}
		if strings.HasPrefix(line, "[") {
			if line == "[package.source]" && inPkg {
				inPkgSource = true
				inPkgNested = false
				continue
			}
			// Nested table under [[package]] like [package.dependencies], [package.extras], or [[package.wheels]]:
			if strings.HasPrefix(line, "[package.") || strings.HasPrefix(line, "[[package.") {
				inPkgSource = false
				inPkgNested = true
				continue
			}
			flush()
			inPkg = false
			inPkgSource = false
			inPkgNested = false
			continue
		}
		if !inPkg || inPkgNested {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		if inPkgSource {
			switch key {
			case "type":
				t := strings.ToLower(unquoteSimple(val))
				switch t {
				case "git", "directory", "file", "url":
					curIsGit = true
				}
			case "url":
				u := unquoteSimple(val)
				if curIsGit && u != "" && !strings.Contains(u, "://") && !strings.HasPrefix(u, ".") && !strings.HasPrefix(u, "/") && !strings.HasPrefix(u, "file:") {
					u = "file:" + u
				}
				curSrc = u
			case "reference":
				curGitRef = unquoteSimple(val)
			case "resolved_reference":
				if curGitRef == "" {
					curGitRef = unquoteSimple(val)
				}
			}
			continue
		}
		switch key {
		case "name":
			curName = unquoteSimple(val)
		case "version":
			curVer = unquoteSimple(val)
		case "source":
			if strings.HasPrefix(val, "{") {
				// uv.lock inline table: source = { git = "..." } or { editable = "..." } / { directory = "..." } / { path = "..." }
				if gitVal := extractInlineTOMLField(val, "git"); gitVal != "" {
					curSrc = gitVal
					curIsGit = true
				} else {
					for _, localKey := range []string{"editable", "directory", "path"} {
						if lv := extractInlineTOMLField(val, localKey); lv != "" {
							if !strings.HasPrefix(lv, ".") && !strings.HasPrefix(lv, "/") && !strings.HasPrefix(lv, "file:") {
								lv = "file:" + lv
							}
							curSrc = lv
							curIsGit = true
							curGitTag = ""
							curGitRef = lv
							break
						}
					}
				}
			} else {
				srcVal := unquoteSimple(val)
				curSrc = srcVal
				if strings.HasPrefix(srcVal, "git+") {
					curIsGit = true
				}
			}
		}
	}
	flush()
	return deps
}

func parseCargoTomlMetadata(path string) (map[string]bool, string) {
	data, err := readBoundedFile(path, MaxLockfileBytes)
	if err != nil {
		return nil, ""
	}
	direct := make(map[string]bool)
	rootPkg := ""
	section := ""
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(stripTOMLComment(sc.Text()))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(strings.Trim(line, "[]"))
			for _, prefix := range []string{"dependencies.", "dev-dependencies.", "build-dependencies."} {
				if strings.HasPrefix(section, prefix) {
					direct[strings.TrimPrefix(section, prefix)] = true
				}
			}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := unquoteSimple(strings.TrimSpace(k))
		val := strings.TrimSpace(v)
		if section == "package" && key == "name" {
			rootPkg = unquoteSimple(val)
		}
		if section == "dependencies" || section == "dev-dependencies" || section == "build-dependencies" || section == "workspace.dependencies" {
			direct[key] = true
		}
	}
	return direct, rootPkg
}

// ParseCargoTomlFile parses Cargo.toml as a fallback when Cargo.lock is absent.
func ParseCargoTomlFile(path string) ([]rawDep, error) {
	data, err := readBoundedFile(path, MaxLockfileBytes)
	if err != nil {
		return nil, err
	}
	var deps []rawDep
	section := ""
	var subDep *rawDep
	flushSub := func() {
		if subDep != nil && subDep.Name != "" {
			deps = append(deps, *subDep)
		}
		subDep = nil
	}

	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(stripTOMLComment(sc.Text()))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			flushSub()
			section = strings.TrimSpace(strings.Trim(line, "[]"))
			for _, prefix := range []string{"dependencies.", "dev-dependencies.", "build-dependencies."} {
				if strings.HasPrefix(section, prefix) {
					subDep = &rawDep{
						Ecosystem:    EcosystemCargo,
						Name:         strings.TrimPrefix(section, prefix),
						LockfilePath: path,
						Direct:       true,
					}
					break
				}
			}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := unquoteSimple(strings.TrimSpace(k))
		val := strings.TrimSpace(v)

		if subDep != nil {
			switch key {
			case "version":
				rawV := unquoteSimple(val)
				subDep.RawVersion = rawV
				subDep.Version = cleanSemverRange(rawV)
			case "git":
				subDep.SourceURL = unquoteSimple(val)
				subDep.GitSource = true
			case "path":
				p := unquoteSimple(val)
				subDep.SourceURL = p
				subDep.GitSource = true
				subDep.GitTag = ""
				subDep.GitRef = p
				subDep.RawVersion = p
			case "tag":
				t := unquoteSimple(val)
				subDep.GitTag = t
				if subDep.Version == "" {
					subDep.RawVersion = t
					subDep.Version = t
				}
			case "branch", "rev":
				subDep.GitRef = unquoteSimple(val)
			}
			continue
		}

		if section == "dependencies" || section == "dev-dependencies" || section == "build-dependencies" || section == "workspace.dependencies" {
			var rawVer, srcURL, gitTag, gitRef string
			isGit := false
			if strings.HasPrefix(val, "{") {
				rawVer = extractInlineTOMLField(val, "version")
				srcURL = extractInlineTOMLField(val, "git")
				pathVal := extractInlineTOMLField(val, "path")
				gitTag = extractInlineTOMLField(val, "tag")
				gitRef = extractInlineTOMLField(val, "rev")
				if gitRef == "" {
					gitRef = extractInlineTOMLField(val, "branch")
				}
				if pathVal != "" {
					srcURL = pathVal
					isGit = true
					gitTag = ""
					gitRef = pathVal
					rawVer = pathVal
				} else if srcURL != "" {
					isGit = true
				}
				if rawVer == "" && gitTag != "" {
					rawVer = gitTag
				}
			} else {
				rawVer = unquoteSimple(val)
			}
			deps = append(deps, rawDep{
				Ecosystem:    EcosystemCargo,
				Name:         key,
				Version:      cleanSemverRange(rawVer),
				RawVersion:   rawVer,
				SourceURL:    srcURL,
				GitSource:    isGit,
				GitTag:       gitTag,
				GitRef:       gitRef,
				LockfilePath: path,
				Direct:       true,
			})
		}
	}
	flushSub()
	return deps, nil
}

// --- Python: uv.lock, poetry.lock, pyproject.toml, requirements.txt ---

// ParseUVLockFile parses a uv.lock file ([[package]] blocks).
func ParseUVLockFile(path string) ([]rawDep, error) {
	data, err := readBoundedFile(path, MaxLockfileBytes)
	if err != nil {
		return nil, err
	}
	return parseTOMLPackageLock(data, EcosystemPyPI, path), nil
}

// ParsePoetryLockFile parses a poetry.lock file ([[package]] blocks).
func ParsePoetryLockFile(path string) ([]rawDep, error) {
	data, err := readBoundedFile(path, MaxLockfileBytes)
	if err != nil {
		return nil, err
	}
	return parseTOMLPackageLock(data, EcosystemPyPI, path), nil
}

func parsePyProjectDirectNames(path string) map[string]bool {
	deps, err := ParsePyProjectTomlFile(path)
	if err != nil {
		return nil
	}
	out := make(map[string]bool, len(deps))
	for _, d := range deps {
		out[normalizePyPIName(d.Name)] = true
	}
	return out
}

// ParsePyProjectTomlFile parses PEP 621 [project] dependencies and
// [tool.poetry.dependencies] from pyproject.toml.
func ParsePyProjectTomlFile(path string) ([]rawDep, error) {
	data, err := readBoundedFile(path, MaxLockfileBytes)
	if err != nil {
		return nil, err
	}
	var deps []rawDep
	section := ""
	inDepsArray := false

	addPEP508 := func(spec string) {
		if d, ok := parsePEP508Spec(spec, path); ok {
			deps = append(deps, d)
		}
	}

	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(stripTOMLComment(sc.Text()))
		if line == "" {
			continue
		}
		if inDepsArray {
			if idx := indexByteOutsideQuotes(line, ']'); idx >= 0 {
				before := line[:idx]
				for _, item := range extractQuotedStrings(before) {
					addPEP508(item)
				}
				inDepsArray = false
				continue
			}
			for _, item := range extractQuotedStrings(line) {
				addPEP508(item)
			}
			continue
		}

		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(strings.Trim(line, "[]"))
			continue
		}

		if section == "project" || strings.HasPrefix(section, "project.optional-dependencies") {
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			key := strings.TrimSpace(k)
			val := strings.TrimSpace(v)
			if (section == "project" && key == "dependencies") || strings.HasPrefix(section, "project.optional-dependencies") {
				if strings.HasPrefix(val, "[") {
					if idx := indexByteOutsideQuotes(val[1:], ']'); idx >= 0 {
						for _, item := range extractQuotedStrings(val[1 : 1+idx]) {
							addPEP508(item)
						}
					} else {
						for _, item := range extractQuotedStrings(val[1:]) {
							addPEP508(item)
						}
						inDepsArray = true
					}
				}
			}
			continue
		}

		if section == "tool.poetry.dependencies" || section == "tool.poetry.dev-dependencies" || strings.HasSuffix(section, ".dependencies") && strings.HasPrefix(section, "tool.poetry.group.") {
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			name := unquoteSimple(strings.TrimSpace(k))
			if strings.EqualFold(name, "python") {
				continue
			}
			val := strings.TrimSpace(v)
			var rawVer, srcURL, gitTag, gitRef string
			isGit := false
			if strings.HasPrefix(val, "{") {
				rawVer = extractInlineTOMLField(val, "version")
				srcURL = extractInlineTOMLField(val, "git")
				pathVal := extractInlineTOMLField(val, "path")
				urlVal := extractInlineTOMLField(val, "url")
				gitTag = extractInlineTOMLField(val, "tag")
				gitRef = extractInlineTOMLField(val, "rev")
				if gitRef == "" {
					gitRef = extractInlineTOMLField(val, "branch")
				}
				if pathVal != "" {
					if !strings.HasPrefix(pathVal, ".") && !strings.HasPrefix(pathVal, "/") && !strings.HasPrefix(pathVal, "file:") {
						pathVal = "file:" + pathVal
					}
					srcURL = pathVal
					isGit = true
					gitTag = ""
					gitRef = pathVal
					rawVer = pathVal
				} else if urlVal != "" {
					srcURL = urlVal
					isGit = true
					gitTag = ""
					gitRef = urlVal
					if rawVer == "" {
						rawVer = "url"
					}
				} else if srcURL != "" {
					isGit = true
					if rawVer == "" {
						if gitTag != "" {
							rawVer = gitTag
						} else if gitRef != "" {
							rawVer = gitRef
						} else {
							rawVer = "git"
						}
					}
				}
			} else {
				rawVer = unquoteSimple(val)
			}
			deps = append(deps, rawDep{
				Ecosystem:    EcosystemPyPI,
				Name:         name,
				Version:      cleanSemverRange(rawVer),
				RawVersion:   rawVer,
				SourceURL:    srcURL,
				GitSource:    isGit,
				GitTag:       gitTag,
				GitRef:       gitRef,
				LockfilePath: path,
				Direct:       true,
			})
		}
	}
	return deps, nil
}

// ParseRequirementsTxtFile parses a Python requirements.txt file.
func ParseRequirementsTxtFile(path string) ([]rawDep, error) {
	data, err := readBoundedFile(path, MaxLockfileBytes)
	if err != nil {
		return nil, err
	}
	var deps []rawDep
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" || strings.HasPrefix(line, "-") {
			continue
		}
		if d, ok := parsePEP508Spec(line, path); ok {
			deps = append(deps, d)
		}
	}
	return deps, nil
}

func parsePEP508Spec(rawSpec, path string) (rawDep, bool) {
	s := strings.TrimSpace(rawSpec)
	// Strip environment marker (e.g. `; python_version >= "3.10"`).
	if idx := strings.IndexByte(s, ';'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if s == "" {
		return rawDep{}, false
	}
	// Handle direct URL reference: `pkg @ git+https://github.com/owner/repo@v1.2.3`
	// or `pkg @ git+https://github.com/owner/repo@fix/security`.
	if left, right, ok := strings.Cut(s, "@"); ok {
		name := stripPEP508Extras(strings.TrimSpace(left))
		urlPart := strings.TrimSpace(right)
		if name == "" {
			return rawDep{}, false
		}
		isGit := strings.HasPrefix(urlPart, "git+") || strings.HasPrefix(urlPart, "git://") || strings.HasPrefix(urlPart, "github:")
		ref := ""
		// Find '@' after scheme://host/ so user@host is ignored while
		// slash-containing refs like @fix/security are preserved intact.
		searchFrom := 0
		if schemeIdx := strings.Index(urlPart, "://"); schemeIdx >= 0 {
			rest := urlPart[schemeIdx+3:]
			if slashIdx := strings.IndexByte(rest, '/'); slashIdx >= 0 {
				searchFrom = schemeIdx + 3 + slashIdx + 1
			}
		}
		if searchFrom < len(urlPart) {
			if atRel := strings.IndexByte(urlPart[searchFrom:], '@'); atRel >= 0 {
				ref = strings.TrimSpace(urlPart[searchFrom+atRel+1:])
				if hashIdx := strings.IndexByte(ref, '#'); hashIdx >= 0 {
					ref = strings.TrimSpace(ref[:hashIdx])
				}
			}
		}
		gitTag := ""
		rawVer := ref
		if isGit {
			if ref != "" && !strings.Contains(ref, "/") {
				bare := strings.TrimPrefix(ref, "v")
				if len(bare) > 0 && bare[0] >= '0' && bare[0] <= '9' && ValidateTag(ref) == nil {
					gitTag = ref
				}
			}
			if rawVer == "" {
				rawVer = "git"
			}
		} else if rawVer == "" {
			// Direct archive/URL reference (e.g. .whl/.tar.gz): preserve non-empty
			// RawVersion marker so fetch/cache lookup never falls back to DefaultReleaseTag.
			rawVer = "url"
		}
		return rawDep{
			Ecosystem:    EcosystemPyPI,
			Name:         name,
			Version:      cleanSemverRange(gitTag),
			RawVersion:   rawVer,
			SourceURL:    urlPart,
			GitSource:    isGit,
			GitTag:       gitTag,
			GitRef:       ref,
			LockfilePath: path,
			Direct:       true,
		}, true
	}

	// Split at version comparator: ==, >=, <=, ~=, !=, >, <, =
	opIdx := strings.IndexAny(s, "=<>~!")
	var namePart, verPart string
	if opIdx >= 0 {
		namePart = strings.TrimSpace(s[:opIdx])
		verPart = strings.TrimSpace(s[opIdx:])
	} else {
		namePart = strings.TrimSpace(s)
	}
	name := stripPEP508Extras(namePart)
	if name == "" {
		return rawDep{}, false
	}
	// Take first constraint if comma-separated (e.g. ">=0.111.0,<1.0.0"),
	// and reject the candidate if any clause in verPart explicitly excludes it (e.g. "!=2.32.0").
	clauses := strings.Split(verPart, ",")
	firstVer := strings.TrimSpace(clauses[0])
	cleaned := cleanSemverRange(firstVer)
	if cleaned != "" && len(clauses) > 1 {
		for _, cl := range clauses[1:] {
			c := strings.TrimSpace(cl)
			if strings.HasPrefix(c, "!=") {
				excl := strings.TrimSpace(strings.TrimPrefix(c, "!="))
				if excl == cleaned || strings.TrimSuffix(excl, ".*") == cleaned {
					cleaned = ""
					break
				}
			}
		}
	}
	return rawDep{
		Ecosystem:    EcosystemPyPI,
		Name:         name,
		Version:      cleaned,
		RawVersion:   verPart,
		LockfilePath: path,
		Direct:       true,
	}, true
}

func stripPEP508Extras(name string) string {
	if idx := strings.IndexByte(name, '['); idx >= 0 {
		return strings.TrimSpace(name[:idx])
	}
	return strings.TrimSpace(name)
}

// --- Small pure-Go helpers ---

func unquoteSimple(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}


func countLeadingSpaces(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			n++
		} else if s[i] == '\t' {
			n += 2
		} else {
			break
		}
	}
	return n
}

func stripTOMLComment(line string) string {
	inDouble := false
	inSingle := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && inDouble {
			escaped = true
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
		} else if c == '\'' && !inDouble {
			inSingle = !inSingle
		} else if c == '#' && !inDouble && !inSingle {
			return line[:i]
		}
	}
	return line
}

func extractInlineTOMLField(inlineTable, field string) string {
	s := strings.TrimSpace(inlineTable)
	s = strings.TrimPrefix(s, "{")
	s = strings.TrimSuffix(s, "}")
	// Split on commas outside quotes/brackets.
	var parts []string
	start := 0
	inQuote := byte(0)
	bracketDepth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote != 0 {
			if c == inQuote && (i == 0 || s[i-1] != '\\') {
				inQuote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			inQuote = c
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
		case ',':
			if bracketDepth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	for _, p := range parts {
		k, v, ok := strings.Cut(p, "=")
		if !ok {
			continue
		}
		if strings.TrimSpace(k) == field {
			return unquoteSimple(strings.TrimSpace(v))
		}
	}
	return ""
}

func extractQuotedStrings(s string) []string {
	var out []string
	for i := 0; i < len(s); i++ {
		if s[i] == '"' || s[i] == '\'' {
			q := s[i]
			start := i + 1
			j := start
			for j < len(s) {
				if s[j] == '\\' && q == '"' {
					j += 2
					continue
				}
				if s[j] == q {
					break
				}
				j++
			}
			if j < len(s) {
				out = append(out, s[start:j])
				i = j
			}
		}
	}
	return out
}

func cleanSemverRange(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || s == "*" || strings.EqualFold(s, "latest") {
		return ""
	}
	// If there is a space or comma separated range, take the first token.
	if idx := strings.IndexAny(s, " ,|"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	// Never turn an exclusion (!=2.32.0), exclusive upper bound (<2.32.0),
	// or exclusive lower bound (>2.32.0) into an exact resolved version.
	if strings.HasPrefix(s, "!=") ||
		(strings.HasPrefix(s, "<") && !strings.HasPrefix(s, "<=")) ||
		(strings.HasPrefix(s, ">") && !strings.HasPrefix(s, ">=")) {
		return ""
	}
	s = strings.TrimLeft(s, "^~>=<!=")
	s = strings.TrimSpace(s)
	// Reject non-version strings like "workspace:*" or "file:../foo" or URLs.
	if strings.Contains(s, ":") || strings.HasPrefix(s, ".") || strings.HasPrefix(s, "/") {
		return ""
	}
	return s
}

// indexByteOutsideQuotes returns the index of the first occurrence of target in
// s that is not inside single or double quotes (respecting backslash escapes).
func indexByteOutsideQuotes(s string, target byte) int {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == target {
			return i
		}
	}
	return -1
}

// parseGitSourceRef extracts an explicit Git ?tag=<tag> or commit/branch ref
// from Cargo/uv Git source URLs like "git+https://github.com/acme/lib?tag=patched#abcdef".
func parseGitSourceRef(src string) (tag string, ref string) {
	s := strings.TrimSpace(src)
	if s == "" {
		return "", ""
	}
	if hashIdx := strings.IndexByte(s, '#'); hashIdx >= 0 {
		ref = strings.TrimSpace(s[hashIdx+1:])
		s = s[:hashIdx]
	}
	if qIdx := strings.IndexByte(s, '?'); qIdx >= 0 {
		query := s[qIdx+1:]
		for _, part := range strings.Split(query, "&") {
			k, v, ok := strings.Cut(part, "=")
			if !ok {
				continue
			}
			k = strings.ToLower(strings.TrimSpace(k))
			v = strings.TrimSpace(v)
			if v == "" {
				continue
			}
			switch k {
			case "tag":
				tag = v
				if ref == "" {
					ref = v
				}
			case "branch", "rev":
				if ref == "" {
					ref = v
				}
			}
		}
	}
	return tag, ref
}

// isExplicitDependencySource reports whether rd comes from a Git dependency,
// local filesystem path, Go replace directive, or explicit GitHub repository
// URL (as opposed to an ordinary npm/Yarn registry tarball download URL).
func isExplicitDependencySource(rd rawDep) bool {
	if rd.GitSource {
		return true
	}
	src := strings.TrimSpace(rd.SourceURL)
	if src == "" {
		return false
	}
	if rd.Ecosystem == EcosystemGo || rd.Ecosystem == EcosystemPyPI {
		return true
	}
	if strings.HasPrefix(src, ".") || strings.HasPrefix(src, "/") || strings.HasPrefix(src, "file:") {
		return true
	}
	if _, _, ok := ExtractGitHubRepoFromURL(src); ok {
		return true
	}
	return false
}
