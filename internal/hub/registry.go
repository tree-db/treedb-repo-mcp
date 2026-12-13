package hub

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/buger/jsonparser"
	"github.com/tree-db/treedb-repo-mcp/internal/depresolve"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	// RegistryFormatVersion is the current supported static catalog schema version.
	RegistryFormatVersion = 1

	// DefaultRegistryURL is the default static GitHub Pages URL for the federated catalog.
	DefaultRegistryURL = "https://tree-db.github.io/treedb-repo-mcp/v1/registry.json"

	// CommunityMirrorRepo is the sole permitted source_repo for community_mirror entries.
	CommunityMirrorRepo = "snissn/treedb-index-mirror"

	// CoreProjectRepo is the core treedb-repo-mcp repository.
	CoreProjectRepo = "tree-db/treedb-repo-mcp"

	// ProvenanceModeUpstream indicates packs published on the upstream repo's GitHub Releases
	// (or curated corpus packs published under a dedicated pack_tag).
	ProvenanceModeUpstream = "upstream_release"

	// ProvenanceModeCommunityMirror indicates packs published under the community mirror repo.
	ProvenanceModeCommunityMirror = "community_mirror"

	// MaxRegistryBytes caps registry JSON file/response reads to 16 MiB.
	MaxRegistryBytes int64 = 16 << 20
)

// RegistryEntry describes a single repository or corpus pack in the federated hub catalog.
type RegistryEntry struct {
	RegistryFormatVersion int              `json:"registry_format_version"`
	Repo                  string           `json:"repo"`
	Title                 string           `json:"title,omitempty"`
	Description           string           `json:"description,omitempty"`
	Homepage              string           `json:"homepage,omitempty"`
	LicenseSPDX           string           `json:"license_spdx"`
	SourceKind            string           `json:"source_kind,omitempty"`
	PackTag               string           `json:"pack_tag,omitempty"`
	Topics                []string         `json:"topics,omitempty"`
	Packages              []PackageMapping `json:"packages,omitempty"`
	Provenance            Provenance       `json:"provenance"`
}

// PackageMapping maps an ecosystem package name to a repository and release tag template.
type PackageMapping struct {
	Ecosystem   string `json:"ecosystem"`
	Name        string `json:"name"`
	TagTemplate string `json:"tag_template,omitempty"`
}

// Provenance defines where release packs are hosted and whether attestation is required.
type Provenance struct {
	Mode                string `json:"mode"`
	SourceRepo          string `json:"source_repo"`
	AttestationRequired bool   `json:"attestation_required"`
}

// Catalog is the canonical aggregated static catalog emitted to v1/registry.json.
type Catalog struct {
	RegistryFormatVersion int             `json:"registry_format_version"`
	Entries               []RegistryEntry `json:"entries"`
}

// PackageIndexEntry is a single lookup record in v1/packages.json.
type PackageIndexEntry struct {
	Repo        string     `json:"repo"`
	Ecosystem   string     `json:"ecosystem"`
	Name        string     `json:"name"`
	TagTemplate string     `json:"tag_template,omitempty"`
	Provenance  Provenance `json:"provenance"`
}

// PackagesIndex is the lookup index emitted to v1/packages.json keyed by "<ecosystem>:<name>".
type PackagesIndex struct {
	RegistryFormatVersion int                          `json:"registry_format_version"`
	Packages              map[string]PackageIndexEntry `json:"packages"`
}

// ValidateEntry strictly validates a RegistryEntry.
func ValidateEntry(entry RegistryEntry) error {
	if entry.RegistryFormatVersion != RegistryFormatVersion {
		return fmt.Errorf("hub: unsupported registry_format_version %d (want %d)", entry.RegistryFormatVersion, RegistryFormatVersion)
	}
	repo, err := depresolve.ValidateGitHubRepo(entry.Repo)
	if err != nil {
		return fmt.Errorf("hub: invalid repo %q: %w", entry.Repo, err)
	}
	if strings.TrimSpace(entry.LicenseSPDX) == "" {
		return fmt.Errorf("hub: entry %q missing required license_spdx", repo)
	}
	if strings.TrimSpace(entry.Homepage) != "" {
		if err := validateHTTPSURL(entry.Homepage); err != nil {
			return fmt.Errorf("hub: entry %q invalid homepage: %w", repo, err)
		}
	}
	sourceKind := strings.TrimSpace(entry.SourceKind)
	if sourceKind != "" && sourceKind != "git_repo" && sourceKind != "corpus" {
		return fmt.Errorf("hub: entry %q invalid source_kind %q (want git_repo or corpus)", repo, entry.SourceKind)
	}
	packTag := strings.TrimSpace(entry.PackTag)
	if packTag != "" {
		if err := depresolve.ValidateTag(packTag); err != nil {
			return fmt.Errorf("hub: entry %q invalid pack_tag: %w", repo, err)
		}
	}

	seenPkg := make(map[string]struct{}, len(entry.Packages))
	for i, pkg := range entry.Packages {
		if !isValidEcosystem(pkg.Ecosystem) {
			return fmt.Errorf("hub: entry %q packages[%d] invalid ecosystem %q (want go, npm, cargo, or pypi)", repo, i, pkg.Ecosystem)
		}
		name := strings.TrimSpace(pkg.Name)
		if name == "" {
			return fmt.Errorf("hub: entry %q packages[%d] missing package name", repo, i)
		}
		if pkg.TagTemplate != "" {
			if err := validateTagTemplate(pkg.TagTemplate); err != nil {
				return fmt.Errorf("hub: entry %q packages[%d] invalid tag_template: %w", repo, i, err)
			}
		}
		key := pkg.Ecosystem + ":" + strings.ToLower(name)
		if _, dup := seenPkg[key]; dup {
			return fmt.Errorf("hub: entry %q has duplicate package mapping %q", repo, key)
		}
		seenPkg[key] = struct{}{}
	}

	if err := validateProvenance(repo, sourceKind, packTag, entry.Provenance); err != nil {
		return err
	}
	return nil
}

func isValidEcosystem(eco string) bool {
	switch eco {
	case depresolve.EcosystemGo, depresolve.EcosystemNPM, depresolve.EcosystemCargo, depresolve.EcosystemPyPI:
		return true
	default:
		return false
	}
}

func validateHTTPSURL(raw string) error {
	s := strings.TrimSpace(raw)
	u, err := url.Parse(s)
	if err != nil {
		return fmt.Errorf("parse URL %q: %w", raw, err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("URL %q must use https:// scheme", raw)
	}
	if strings.TrimSpace(u.Host) == "" {
		return fmt.Errorf("URL %q missing host", raw)
	}
	return nil
}

func validateTagTemplate(tmpl string) error {
	sample := strings.ReplaceAll(tmpl, "{version}", "1.0.0")
	return depresolve.ValidateTag(sample)
}

func validateProvenance(repo, sourceKind, packTag string, prov Provenance) error {
	srcRepo, err := depresolve.ValidateGitHubRepo(prov.SourceRepo)
	if err != nil {
		return fmt.Errorf("hub: entry %q invalid provenance.source_repo %q: %w", repo, prov.SourceRepo, err)
	}
	switch prov.Mode {
	case ProvenanceModeCommunityMirror:
		if strings.EqualFold(srcRepo, CoreProjectRepo) {
			return fmt.Errorf("hub: entry %q community_mirror provenance.source_repo must not be %q (must be %q)", repo, CoreProjectRepo, CommunityMirrorRepo)
		}
		if !strings.EqualFold(srcRepo, CommunityMirrorRepo) {
			return fmt.Errorf("hub: entry %q community_mirror provenance.source_repo %q must be %q", repo, srcRepo, CommunityMirrorRepo)
		}
		return nil
	case ProvenanceModeUpstream:
		if strings.EqualFold(srcRepo, repo) {
			return nil
		}
		if sourceKind == "corpus" && packTag != "" {
			return nil
		}
		return fmt.Errorf("hub: entry %q upstream_release provenance.source_repo %q must equal repo %q (unless source_kind=\"corpus\" with non-empty pack_tag)", repo, srcRepo, repo)
	default:
		return fmt.Errorf("hub: entry %q invalid provenance.mode %q (want %q or %q)", repo, prov.Mode, ProvenanceModeUpstream, ProvenanceModeCommunityMirror)
	}
}

// DecodeRegistryEntry decodes a single RegistryEntry from JSON bytes using internal/jsoncodec.
func DecodeRegistryEntry(data []byte) (RegistryEntry, error) {
	var entry RegistryEntry
	var scratch []byte
	err := jsoncodec.DecodeObject(data, func(key, value []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "registry_format_version":
			v, err := jsoncodec.Int(value, dt)
			if err != nil {
				return fmt.Errorf("registry_format_version: %w", err)
			}
			entry.RegistryFormatVersion = v
		case "repo":
			v, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return fmt.Errorf("repo: %w", err)
			}
			entry.Repo = v
		case "title":
			v, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return fmt.Errorf("title: %w", err)
			}
			entry.Title = v
		case "description":
			v, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return fmt.Errorf("description: %w", err)
			}
			entry.Description = v
		case "homepage":
			v, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return fmt.Errorf("homepage: %w", err)
			}
			entry.Homepage = v
		case "license_spdx":
			v, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return fmt.Errorf("license_spdx: %w", err)
			}
			entry.LicenseSPDX = v
		case "source_kind":
			v, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return fmt.Errorf("source_kind: %w", err)
			}
			entry.SourceKind = v
		case "pack_tag":
			v, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return fmt.Errorf("pack_tag: %w", err)
			}
			entry.PackTag = v
		case "topics":
			v, err := jsoncodec.StringSlice(value, dt, &scratch)
			if err != nil {
				return fmt.Errorf("topics: %w", err)
			}
			entry.Topics = v
		case "packages":
			if dt == jsonparser.Null {
				entry.Packages = nil
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("packages: expected array, got %v", dt)
			}
			var pkgs []PackageMapping
			err := jsoncodec.DecodeArray(value, func(elem []byte, edt jsonparser.ValueType) error {
				if edt != jsonparser.Object {
					return fmt.Errorf("packages element: expected object, got %v", edt)
				}
				pm, err := decodePackageMapping(elem)
				if err != nil {
					return err
				}
				pkgs = append(pkgs, pm)
				return nil
			})
			if err != nil {
				return fmt.Errorf("packages: %w", err)
			}
			entry.Packages = pkgs
		case "provenance":
			if dt != jsonparser.Object {
				return fmt.Errorf("provenance: expected object, got %v", dt)
			}
			prov, err := decodeProvenance(value)
			if err != nil {
				return fmt.Errorf("provenance: %w", err)
			}
			entry.Provenance = prov
		}
		return nil
	})
	if err != nil {
		return RegistryEntry{}, err
	}
	return entry, nil
}

func decodePackageMapping(data []byte) (PackageMapping, error) {
	var pm PackageMapping
	var scratch []byte
	err := jsoncodec.DecodeObject(data, func(key, value []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "ecosystem":
			v, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return fmt.Errorf("ecosystem: %w", err)
			}
			pm.Ecosystem = v
		case "name":
			v, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return fmt.Errorf("name: %w", err)
			}
			pm.Name = v
		case "tag_template":
			v, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return fmt.Errorf("tag_template: %w", err)
			}
			pm.TagTemplate = v
		}
		return nil
	})
	return pm, err
}

func decodeProvenance(data []byte) (Provenance, error) {
	var prov Provenance
	var scratch []byte
	err := jsoncodec.DecodeObject(data, func(key, value []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "mode":
			v, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return fmt.Errorf("mode: %w", err)
			}
			prov.Mode = v
		case "source_repo":
			v, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return fmt.Errorf("source_repo: %w", err)
			}
			prov.SourceRepo = v
		case "attestation_required":
			v, err := jsoncodec.Bool(value, dt)
			if err != nil {
				return fmt.Errorf("attestation_required: %w", err)
			}
			prov.AttestationRequired = v
		}
		return nil
	})
	return prov, err
}

// DecodeCatalog decodes a Catalog from JSON bytes using internal/jsoncodec.
func DecodeCatalog(data []byte) (Catalog, error) {
	var cat Catalog
	err := jsoncodec.DecodeObject(data, func(key, value []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "registry_format_version":
			v, err := jsoncodec.Int(value, dt)
			if err != nil {
				return fmt.Errorf("registry_format_version: %w", err)
			}
			cat.RegistryFormatVersion = v
		case "entries":
			if dt == jsonparser.Null {
				cat.Entries = nil
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("entries: expected array, got %v", dt)
			}
			var entries []RegistryEntry
			err := jsoncodec.DecodeArray(value, func(elem []byte, edt jsonparser.ValueType) error {
				if edt != jsonparser.Object {
					return fmt.Errorf("entries element: expected object, got %v", edt)
				}
				ent, err := DecodeRegistryEntry(elem)
				if err != nil {
					return err
				}
				entries = append(entries, ent)
				return nil
			})
			if err != nil {
				return fmt.Errorf("entries: %w", err)
			}
			cat.Entries = entries
		}
		return nil
	})
	if err != nil {
		return Catalog{}, err
	}
	if cat.RegistryFormatVersion != RegistryFormatVersion {
		return Catalog{}, fmt.Errorf("hub: unsupported catalog registry_format_version %d (want %d)", cat.RegistryFormatVersion, RegistryFormatVersion)
	}
	for i, ent := range cat.Entries {
		if err := ValidateEntry(ent); err != nil {
			return Catalog{}, fmt.Errorf("hub: catalog entries[%d]: %w", i, err)
		}
	}
	return cat, nil
}

// LoadRegistryDir deterministically loads and strictly validates all *.json
// files in dir.
func LoadRegistryDir(dir string) ([]RegistryEntry, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("hub: empty registry directory")
	}
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("hub: read registry dir %q: %w", dir, err)
	}

	var files []string
	for _, de := range dirEntries {
		if de.IsDir() {
			continue
		}
		if strings.HasSuffix(de.Name(), ".json") {
			files = append(files, de.Name())
		}
	}
	sort.Strings(files)

	entries := make([]RegistryEntry, 0, len(files))
	seenRepos := make(map[string]string, len(files))
	seenPackages := make(map[string]string)

	for _, name := range files {
		fullPath := filepath.Join(dir, name)
		fi, err := os.Stat(fullPath)
		if err != nil {
			return nil, fmt.Errorf("hub: stat %s: %w", fullPath, err)
		}
		if fi.Size() > MaxRegistryBytes {
			return nil, fmt.Errorf("hub: registry file %s exceeds max size %d bytes", fullPath, MaxRegistryBytes)
		}
		raw, err := os.ReadFile(fullPath)
		if err != nil {
			return nil, fmt.Errorf("hub: read %s: %w", fullPath, err)
		}
		entry, err := DecodeRegistryEntry(raw)
		if err != nil {
			return nil, fmt.Errorf("hub: decode %s: %w", name, err)
		}
		if err := ValidateEntry(entry); err != nil {
			return nil, fmt.Errorf("hub: validate %s: %w", name, err)
		}

		repoKey := strings.ToLower(entry.Repo)
		if prevFile, dup := seenRepos[repoKey]; dup {
			return nil, fmt.Errorf("hub: duplicate repo %q in %s and %s", entry.Repo, prevFile, name)
		}
		seenRepos[repoKey] = name

		for _, pkg := range entry.Packages {
			pkgKey := pkg.Ecosystem + ":" + strings.ToLower(strings.TrimSpace(pkg.Name))
			if prevFile, dup := seenPackages[pkgKey]; dup {
				return nil, fmt.Errorf("hub: duplicate package %q in %s and %s", pkgKey, prevFile, name)
			}
			seenPackages[pkgKey] = name
		}

		entries = append(entries, entry)
	}

	sort.Slice(entries, func(i, j int) bool {
		li := strings.ToLower(entries[i].Repo)
		lj := strings.ToLower(entries[j].Repo)
		if li != lj {
			return li < lj
		}
		return entries[i].Repo < entries[j].Repo
	})

	return entries, nil
}

// BuildStaticSite validates all registry entries in dir and deterministically emits:
//   - outDir/v1/registry.json
//   - outDir/v1/packages.json
//   - outDir/llms.txt
//   - outDir/index.html
func BuildStaticSite(dir, outDir string) (Catalog, error) {
	entries, err := LoadRegistryDir(dir)
	if err != nil {
		return Catalog{}, err
	}
	outDir = strings.TrimSpace(outDir)
	if outDir == "" {
		return Catalog{}, errors.New("hub: empty output directory")
	}

	v1Dir := filepath.Join(outDir, "v1")
	if err := os.MkdirAll(v1Dir, 0o755); err != nil {
		return Catalog{}, fmt.Errorf("hub: mkdir %s: %w", v1Dir, err)
	}

	cat := Catalog{
		RegistryFormatVersion: RegistryFormatVersion,
		Entries:               entries,
	}

	pkgMap := make(map[string]PackageIndexEntry)
	for _, ent := range entries {
		for _, pkg := range ent.Packages {
			key := pkg.Ecosystem + ":" + strings.TrimSpace(pkg.Name)
			pkgMap[key] = PackageIndexEntry{
				Repo:        ent.Repo,
				Ecosystem:   pkg.Ecosystem,
				Name:        pkg.Name,
				TagTemplate: pkg.TagTemplate,
				Provenance:  ent.Provenance,
			}
		}
	}
	pkgIdx := PackagesIndex{
		RegistryFormatVersion: RegistryFormatVersion,
		Packages:              pkgMap,
	}

	regBytes, err := jsoncodec.MarshalIndent(cat, "", "  ")
	if err != nil {
		return Catalog{}, fmt.Errorf("hub: marshal registry.json: %w", err)
	}
	regBytes = append(regBytes, '\n')
	if err := os.WriteFile(filepath.Join(v1Dir, "registry.json"), regBytes, 0o644); err != nil {
		return Catalog{}, fmt.Errorf("hub: write v1/registry.json: %w", err)
	}

	pkgBytes, err := jsoncodec.MarshalIndent(pkgIdx, "", "  ")
	if err != nil {
		return Catalog{}, fmt.Errorf("hub: marshal packages.json: %w", err)
	}
	pkgBytes = append(pkgBytes, '\n')
	if err := os.WriteFile(filepath.Join(v1Dir, "packages.json"), pkgBytes, 0o644); err != nil {
		return Catalog{}, fmt.Errorf("hub: write v1/packages.json: %w", err)
	}

	llmsTxt := renderLLMsTxt(cat)
	if err := os.WriteFile(filepath.Join(outDir, "llms.txt"), []byte(llmsTxt), 0o644); err != nil {
		return Catalog{}, fmt.Errorf("hub: write llms.txt: %w", err)
	}

	indexHTML, err := renderIndexHTML(cat)
	if err != nil {
		return Catalog{}, fmt.Errorf("hub: render index.html: %w", err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "index.html"), indexHTML, 0o644); err != nil {
		return Catalog{}, fmt.Errorf("hub: write index.html: %w", err)
	}

	return cat, nil
}

func renderLLMsTxt(cat Catalog) string {
	var b strings.Builder
	b.WriteString("# TreeDB Federated Pack Catalog\n\n")
	b.WriteString("> Zero-hosting static catalog of TreeDB release packs and curated corpora.\n")
	b.WriteString(fmt.Sprintf("> Format version: %d | Entries: %d\n\n", cat.RegistryFormatVersion, len(cat.Entries)))
	b.WriteString("## Machine-Readable Endpoints\n\n")
	b.WriteString("- `v1/registry.json`: Full catalog of repositories and corpus packs.\n")
	b.WriteString("- `v1/packages.json`: Package ecosystem lookup map (`<ecosystem>:<name>` -> repo & tag template).\n\n")
	b.WriteString("## Entries\n\n")
	for _, ent := range cat.Entries {
		title := ent.Title
		if title == "" {
			title = ent.Repo
		}
		b.WriteString(fmt.Sprintf("### %s (`%s`)\n", title, ent.Repo))
		if ent.Description != "" {
			b.WriteString(fmt.Sprintf("- Description: %s\n", ent.Description))
		}
		b.WriteString(fmt.Sprintf("- License: `%s`\n", ent.LicenseSPDX))
		if ent.SourceKind != "" {
			b.WriteString(fmt.Sprintf("- Source Kind: `%s`\n", ent.SourceKind))
		}
		b.WriteString(fmt.Sprintf("- Provenance: `%s` (source: `%s`, attestation_required: `%t`)\n",
			ent.Provenance.Mode, ent.Provenance.SourceRepo, ent.Provenance.AttestationRequired))
		if ent.PackTag != "" {
			b.WriteString(fmt.Sprintf("- Pack Target: `%s@%s`\n", ent.Provenance.SourceRepo, ent.PackTag))
			b.WriteString(fmt.Sprintf("- Quick Query: `treedb-repo-mcp query --pack %s@%s --remote-range \"<query>\"`\n",
				ent.Provenance.SourceRepo, ent.PackTag))
		}
		if len(ent.Packages) > 0 {
			var pkgParts []string
			for _, p := range ent.Packages {
				if p.TagTemplate != "" {
					pkgParts = append(pkgParts, fmt.Sprintf("%s:%s (%s)", p.Ecosystem, p.Name, p.TagTemplate))
				} else {
					pkgParts = append(pkgParts, fmt.Sprintf("%s:%s", p.Ecosystem, p.Name))
				}
			}
			b.WriteString(fmt.Sprintf("- Packages: %s\n", strings.Join(pkgParts, ", ")))
		}
		if ent.Homepage != "" {
			b.WriteString(fmt.Sprintf("- Homepage: %s\n", ent.Homepage))
		}
		b.WriteString("\n")
	}
	return b.String()
}

var indexHTMLTmpl = template.Must(template.New("hub-index").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>TreeDB Federated Pack Catalog</title>
  <style>
    :root { color-scheme: light dark; font-family: system-ui, -apple-system, sans-serif; }
    body { max-width: 960px; margin: 2rem auto; padding: 0 1rem; line-height: 1.5; }
    header { border-bottom: 1px solid #8884; padding-bottom: 1rem; margin-bottom: 1.5rem; }
    .meta { color: #666; font-size: 0.9rem; }
    .card { border: 1px solid #8884; border-radius: 8px; padding: 1rem 1.25rem; margin-bottom: 1rem; }
    .card h2 { margin: 0 0 0.25rem 0; font-size: 1.15rem; }
    .badge { display: inline-block; font-size: 0.8rem; padding: 0.1rem 0.5rem; border-radius: 4px; border: 1px solid #8885; margin-right: 0.4rem; }
    code { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 0.9em; }
  </style>
</head>
<body>
  <header>
    <h1>TreeDB Federated Pack Catalog</h1>
    <p class="meta">Zero-hosting static catalog (format v{{.RegistryFormatVersion}}) &middot; {{len .Entries}} entries &middot; <a href="v1/registry.json">v1/registry.json</a> &middot; <a href="v1/packages.json">v1/packages.json</a> &middot; <a href="llms.txt">llms.txt</a></p>
  </header>
  <main>
{{- range .Entries}}
    <section class="card">
      <h2>{{if .Title}}{{.Title}}{{else}}{{.Repo}}{{end}} <code>{{.Repo}}</code></h2>
      {{- if .Description}}<p>{{.Description}}</p>{{end}}
      <p>
        <span class="badge">{{.LicenseSPDX}}</span>
        <span class="badge">{{.Provenance.Mode}}</span>
        {{- if .SourceKind}}<span class="badge">{{.SourceKind}}</span>{{end}}
        {{- if .Provenance.AttestationRequired}}<span class="badge">attested</span>{{end}}
      </p>
      <p class="meta">Source repo: <code>{{.Provenance.SourceRepo}}</code>{{if .PackTag}} &middot; Pack tag: <code>{{.PackTag}}</code>{{end}}{{if .Homepage}} &middot; <a href="{{.Homepage}}" rel="noopener noreferrer">Homepage</a>{{end}}</p>
      {{- if .Packages}}
      <p class="meta">Packages:
        {{- range $i, $p := .Packages}}{{if $i}}, {{end}}<code>{{$p.Ecosystem}}:{{$p.Name}}</code>{{end}}
      </p>
      {{- end}}
    </section>
{{- end}}
  </main>
</body>
</html>
`))

func renderIndexHTML(cat Catalog) ([]byte, error) {
	var buf bytes.Buffer
	if err := indexHTMLTmpl.Execute(&buf, cat); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
