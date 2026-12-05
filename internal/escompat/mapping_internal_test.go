package escompat

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func TestBuildIndexScanPlanExactCovered(t *testing.T) {
	root := t.TempDir()
	repoDir := filepath.Join(root, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(root, "data")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	cfg.EnableESCompat = true
	cfg.EnableESWrite = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	defs, err := parseCreateIndexMappings([]byte(`{
		"mappings": {
			"properties": {
				"latency_ms": {"type": "integer"},
				"category": {"type": "keyword"},
				"active": {"type": "boolean"},
				"score": {"type": "double"}
			}
		}
	}`))
	if err != nil {
		t.Fatalf("parseCreateIndexMappings: %v", err)
	}
	col, _, err := createESCollectionWithIndexes(st, "es_plan_test", defs)
	if err != nil {
		t.Fatalf("createESCollectionWithIndexes: %v", err)
	}

	cases := []struct {
		name             string
		body             string
		wantOK           bool
		wantExactCovered bool
	}{
		{
			name:             "single_int64_range",
			body:             `{"query":{"range":{"latency_ms":{"gte":40,"lte":60}}}}`,
			wantOK:           true,
			wantExactCovered: true,
		},
		{
			name:             "single_int64_strict_range",
			body:             `{"query":{"range":{"latency_ms":{"gt":40,"lt":60}}}}`,
			wantOK:           true,
			wantExactCovered: true,
		},
		{
			name:             "single_string_term",
			body:             `{"query":{"term":{"category":"storage"}}}`,
			wantOK:           true,
			wantExactCovered: true,
		},
		{
			name:             "single_bool_term",
			body:             `{"query":{"term":{"active":true}}}`,
			wantOK:           true,
			wantExactCovered: true,
		},
		{
			name:             "single_double_term_not_exact_covered",
			body:             `{"query":{"term":{"score":1.5}}}`,
			wantOK:           true,
			wantExactCovered: false,
		},
		{
			name:             "single_double_inclusive_range_not_exact_covered",
			body:             `{"query":{"range":{"score":{"gte":1.5,"lte":2.5}}}}`,
			wantOK:           true,
			wantExactCovered: false,
		},
		{
			name:             "single_double_strict_lt_not_exact_covered",
			body:             `{"query":{"range":{"score":{"lt":1}}}}`,
			wantOK:           true,
			wantExactCovered: false,
		},
		{
			name:             "single_double_strict_gt_not_exact_covered",
			body:             `{"query":{"range":{"score":{"gt":1}}}}`,
			wantOK:           true,
			wantExactCovered: false,
		},
		{
			name:             "single_double_inexact_decimal_gte_not_exact_covered",
			body:             `{"query":{"range":{"score":{"gte":0.1,"lte":0.5}}}}`,
			wantOK:           true,
			wantExactCovered: false,
		},
		{
			name:             "bool_single_filter_exact_covered",
			body:             `{"query":{"bool":{"filter":[{"range":{"latency_ms":{"gte":40,"lte":60}}}]}}}`,
			wantOK:           true,
			wantExactCovered: true,
		},
		{
			name:             "bool_single_must_exact_covered",
			body:             `{"query":{"bool":{"must":[{"term":{"category":"storage"}}]}}}`,
			wantOK:           true,
			wantExactCovered: true,
		},
		{
			name:             "bool_multi_filter_not_exact_covered",
			body:             `{"query":{"bool":{"filter":[{"term":{"category":"storage"}},{"range":{"latency_ms":{"gte":40,"lte":60}}}]}}}`,
			wantOK:           true,
			wantExactCovered: false,
		},
		{
			name:             "bool_with_must_not_not_exact_covered",
			body:             `{"query":{"bool":{"filter":[{"term":{"category":"storage"}}],"must_not":[{"term":{"active":false}}]}}}`,
			wantOK:           true,
			wantExactCovered: false,
		},
		{
			name:             "bool_with_should_not_exact_covered",
			body:             `{"query":{"bool":{"filter":[{"term":{"category":"storage"}}],"should":[{"term":{"active":true}}]}}}`,
			wantOK:           true,
			wantExactCovered: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := parseSearchRequest([]byte(tc.body))
			if err != nil {
				t.Fatalf("parseSearchRequest: %v", err)
			}
			plan, ok := buildIndexScanPlan(col, req.Query)
			if ok != tc.wantOK {
				t.Fatalf("buildIndexScanPlan ok=%v want %v", ok, tc.wantOK)
			}
			if plan.exactCovered != tc.wantExactCovered {
				t.Fatalf("buildIndexScanPlan exactCovered=%v want %v (plan=%+v)", plan.exactCovered, tc.wantExactCovered, plan)
			}
		})
	}
}
