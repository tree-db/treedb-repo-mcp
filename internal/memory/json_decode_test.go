package memory

import "testing"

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
