package okf

import (
	"path"
	"strings"
)

// BundleRegistry maps normalized repo-relative paths to their discovered OKF
// bundle root. It is safe for concurrent read-only access after DiscoverBundleRoots
// returns (zero mutexes on worker hot paths).
type BundleRegistry struct {
	isCorpus bool
	explicit map[string]BundleInfo // dir ("" for root) -> BundleInfo for dirs with okf_version/license index.md
	hasIndex map[string]bool       // dir ("" for root) -> true if dir/index.md exists
}

// DiscoverBundleRoots inspects candidatePaths and probes ancestor `index.md`
// files via `readIndexHeader` (memoized per directory) so both full-repo syncs
// (`SyncRepo`) and single-file incremental syncs (`SyncRepoPaths` / commit
// overlays) resolve nested bundle roots identically.
func DiscoverBundleRoots(
	candidatePaths []string,
	isCorpus bool,
	readIndexHeader func(relIndexPath string) ([]byte, bool),
) *BundleRegistry {
	reg := &BundleRegistry{
		isCorpus: isCorpus,
		explicit: make(map[string]BundleInfo),
		hasIndex: make(map[string]bool),
	}

	probed := make(map[string]struct{})
	probeDir := func(dir string) {
		if _, done := probed[dir]; done {
			return
		}
		probed[dir] = struct{}{}
		if readIndexHeader == nil {
			return
		}
		idxPath := "index.md"
		if dir != "" {
			idxPath = dir + "/index.md"
		}
		raw, ok := readIndexHeader(idxPath)
		if !ok {
			return
		}
		reg.hasIndex[dir] = true
		if !HasLeadingFrontmatterDelimiter(raw) {
			return
		}
		doc := ParseDocument(idxPath, dir, raw)
		if doc.FrontmatterErr == nil && (doc.OKFSpecVersion != "" || doc.License != "") {
			reg.explicit[dir] = BundleInfo{
				Root:        dir,
				OKFVersion:  doc.OKFSpecVersion,
				Title:       doc.Title,
				Description: doc.Description,
				License:     doc.License,
				Explicit:    true,
			}
		}
	}

	for _, p := range candidatePaths {
		norm := NormalizeRelPath(p)
		if norm == "" || hasDotPathSegment(norm) || !strings.HasSuffix(norm, ".md") {
			continue
		}
		dir := parentDir(norm)
		for {
			probeDir(dir)
			if dir == "" {
				break
			}
			dir = parentDir(dir)
		}
	}
	return reg
}

// BundleForPath returns whether normPath falls inside a discovered OKF bundle
// (explicit `okf_version` root or contiguous `index.md` chain) and its BundleInfo.
//
// Resolution priority:
//  1. Deepest ancestor directory D with an explicit `okf_version`/`license` `D/index.md`.
//  2. Shallowest ancestor directory in the contiguous `index.md` chain walking
//     upward from path.Dir(normPath) (so `bundles/acme_retail/tables/orders.md`
//     with `bundles/acme_retail/index.md` + `bundles/acme_retail/tables/index.md`
//     and no `bundles/index.md` resolves to `bundles/acme_retail`).
//  3. Not inside an explicit/index-anchored bundle: returns (false, BundleInfo{Root: ""});
//     callers with a standalone `RoleConcept` `.md` file use root `""` when isCorpus
//     or when frontmatter defines `type`.
func (r *BundleRegistry) BundleForPath(relPath string) (bool, BundleInfo) {
	if r == nil {
		return false, BundleInfo{}
	}
	norm := NormalizeRelPath(relPath)
	if norm == "" || hasDotPathSegment(norm) {
		return false, BundleInfo{}
	}

	// 1. Deepest explicit bundle root (index.md with okf_version or license).
	dir := parentDir(norm)
	for {
		if info, ok := r.explicit[dir]; ok {
			return true, info
		}
		if dir == "" {
			break
		}
		dir = parentDir(dir)
	}

	// 2. Contiguous index.md chain upward from parentDir(norm).
	dir = parentDir(norm)
	chainTop := ""
	inChain := false
	for {
		if r.hasIndex[dir] {
			chainTop = dir
			inChain = true
		} else if inChain {
			break
		}
		if dir == "" {
			break
		}
		dir = parentDir(dir)
	}
	if inChain {
		return true, BundleInfo{Root: chainTop}
	}

	return false, BundleInfo{Root: ""}
}

// ExplicitBundles returns all explicitly discovered bundle roots (index.md with okf_version/license).
func (r *BundleRegistry) ExplicitBundles() []BundleInfo {
	if r == nil || len(r.explicit) == 0 {
		return nil
	}
	out := make([]BundleInfo, 0, len(r.explicit))
	for _, info := range r.explicit {
		out = append(out, info)
	}
	return out
}

// NormalizeRelPath normalizes a repo-relative path to clean `/`-separated form
// with no leading `./` or `/`. Returns "" for "." or empty paths.
func NormalizeRelPath(p string) string {
	s := strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if s == "" {
		return ""
	}
	s = strings.TrimPrefix(s, "/")
	cleaned := path.Clean(s)
	if cleaned == "." || cleaned == "/" {
		return ""
	}
	cleaned = strings.TrimPrefix(cleaned, "./")
	return cleaned
}

func parentDir(normPath string) string {
	d := path.Dir(normPath)
	if d == "." || d == "/" {
		return ""
	}
	return d
}

func hasDotPathSegment(normPath string) bool {
	if normPath == "" {
		return false
	}
	for _, seg := range strings.Split(normPath, "/") {
		if strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}
