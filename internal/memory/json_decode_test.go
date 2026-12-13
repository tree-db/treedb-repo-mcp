package memory

import (
	"slices"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

func TestDecodeMemoryRecordObservationsRoundTrip(t *testing.T) {
	wantObs := []string{"first observation", "with \"quotes\" and\nnewline", "café"}
	in := MemoryRecord{
		ID:           "sm_ent_test",
		Namespace:    "server_memory",
		Kind:         "fact",
		Title:        "Alpha",
		Body:         "first observation\nwith \"quotes\" and\nnewline\ncafé",
		Observations: wantObs,
		TagsText:     "Service",
		Active:       true,
	}
	raw, err := jsoncodec.Marshal(&in)
	if err != nil {
		t.Fatalf("jsoncodec.Marshal: %v", err)
	}
	var got MemoryRecord
	if err := DecodeMemoryRecord(raw, &got); err != nil {
		t.Fatalf("DecodeMemoryRecord: %v", err)
	}
	if !slices.Equal(got.Observations, wantObs) {
		t.Fatalf("Observations = %#v, want %#v", got.Observations, wantObs)
	}
	if got.Title != in.Title || got.TagsText != in.TagsText || got.Body != in.Body || !got.Active {
		t.Fatalf("unexpected decoded record: %+v", got)
	}
}

func TestDecodeRetainInputContentAlias(t *testing.T) {
	var in RetainInput
	if err := DecodeRetainInput([]byte(`{"kind":"fact","title":"T","content":"via content"}`), &in); err != nil {
		t.Fatalf("DecodeRetainInput(content): %v", err)
	}
	if in.Body != "via content" {
		t.Fatalf("expected Body=%q, got %q", "via content", in.Body)
	}

	// Explicit body takes precedence over content regardless of field order.
	var inBoth RetainInput
	if err := DecodeRetainInput([]byte(`{"content":"fallback","body":"explicit"}`), &inBoth); err != nil {
		t.Fatalf("DecodeRetainInput(content+body): %v", err)
	}
	if inBoth.Body != "explicit" {
		t.Fatalf("expected explicit Body=%q, got %q", "explicit", inBoth.Body)
	}

	var inBothRev RetainInput
	if err := DecodeRetainInput([]byte(`{"body":"explicit","content":"fallback"}`), &inBothRev); err != nil {
		t.Fatalf("DecodeRetainInput(body+content): %v", err)
	}
	if inBothRev.Body != "explicit" {
		t.Fatalf("expected explicit Body=%q, got %q", "explicit", inBothRev.Body)
	}
}
