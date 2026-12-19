package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestReviewContextPageErrorHints(t *testing.T) {
	validSHA := strings.Repeat("a", 40)

	cases := []struct {
		name   string
		params reviewContextParams
		want   []string
	}{
		{
			name:   "missing base_ref",
			params: reviewContextParams{View: "evidence", Ref: validSHA},
			want:   []string{"views require full base_ref and ref commit SHAs", "missing base_ref"},
		},
		{
			name:   "missing ref",
			params: reviewContextParams{View: "outline", BaseRef: validSHA},
			want:   []string{"views require full base_ref and ref commit SHAs", "missing ref"},
		},
		{
			name:   "short base_ref and missing ref",
			params: reviewContextParams{View: "evidence", BaseRef: "abc1234"},
			want:   []string{"invalid base_ref", "missing ref"},
		},
		{
			name:   "unknown view lists valid views",
			params: reviewContextParams{View: "bogus", BaseRef: validSHA, Ref: validSHA},
			want:   []string{"unknown view", "outline", "evidence"},
		},
	}
	for _, tc := range cases {
		got := tc.params.pageError()
		for _, sub := range tc.want {
			if !strings.Contains(got, sub) {
				t.Fatalf("%s: pageError()=%q, want substring %q", tc.name, got, sub)
			}
		}
	}
}

func TestGetFileContextMissingPathErrorIncludesExample(t *testing.T) {
	srv := &Server{}
	args, _ := json.Marshal(map[string]any{"start_line": 1, "end_line": 20})
	res := srv.dispatchTool(context.Background(), "get_file_context", args)
	if !res.IsError || len(res.Content) == 0 {
		t.Fatalf("expected error result, got %+v", res)
	}
	got := res.Content[0].Text
	for _, sub := range []string{"path or paths is required", `paths=[{"path":"pkg/x.go"`} {
		if !strings.Contains(got, sub) {
			t.Fatalf("error=%q, want substring %q", got, sub)
		}
	}
}
