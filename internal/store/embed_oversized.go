package store

import (
	"context"
	"errors"
	"log"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/snissn/gomap/TreeDB/collections/embedding"
)

const (
	maxOversizedEmbedRetries = 6
	minOversizedEmbedRunes   = 128
)

var (
	llamaInputTokensRe = regexp.MustCompile(`(?i)input\s*\(\s*(\d+)\s+tokens?\s*\)`)
	llamaBatchSizeRe   = regexp.MustCompile(`(?i)current\s+batch\s+size:\s*(\d+)`)
)

// effectiveEmbedderMaxTokens returns the real per-input token limit enforced by
// the embedder, taking the minimum positive value of cfgMaxTokens and any
// ContextWindowReporter limit reported by emb.
func effectiveEmbedderMaxTokens(cfgMaxTokens int, emb embedding.Embedder) int {
	limit := cfgMaxTokens
	if rep, ok := emb.(embedding.ContextWindowReporter); ok {
		if repMax := rep.MaxContextTokens(); repMax > 0 && (limit <= 0 || repMax < limit) {
			limit = repMax
		}
	}
	return limit
}

// isOversizedEmbedError reports whether err is an unmistakable per-input
// token/context/physical-batch-size rejection from an embedding server.
// Transient transport, auth, rate-limit, gateway, and cancellation errors
// always return false so callers fail closed.
func isOversizedEmbedError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, nonOversized := range []string{
		"http 401",
		"http 403",
		"http 429",
		"http 502",
		"http 503",
		"http 504",
	} {
		if strings.Contains(msg, nonOversized) {
			return false
		}
	}
	for _, marker := range []string{
		"too large to process",
		"physical batch size",
		"maximum context length",
		"exceeds context",
		"exceeds the context",
		"exceeds model context",
		"context length exceeded",
		"too many tokens",
		"token limit",
		"input is too long",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func parseReportedTokenLimit(errMsg string) (gotTokens, maxTokens int, ok bool) {
	mGot := llamaInputTokensRe.FindStringSubmatch(errMsg)
	mMax := llamaBatchSizeRe.FindStringSubmatch(errMsg)
	if len(mGot) < 2 || len(mMax) < 2 {
		return 0, 0, false
	}
	g, err1 := strconv.Atoi(mGot[1])
	mx, err2 := strconv.Atoi(mMax[1])
	if err1 != nil || err2 != nil || mx <= 0 || g <= mx {
		return 0, 0, false
	}
	return g, mx, true
}

func truncateUTF8Runes(b []byte, maxRunes int) []byte {
	if maxRunes <= 0 {
		return nil
	}
	count := 0
	for i := 0; i < len(b); {
		if count == maxRunes {
			return b[:i]
		}
		_, size := utf8.DecodeRune(b[i:])
		if size <= 0 {
			break
		}
		i += size
		count++
	}
	return b
}

func (s *Store) clonePlaceholderVec() []float32 {
	if len(s.placeholderVec) > 0 {
		cp := make([]float32, len(s.placeholderVec))
		copy(cp, s.placeholderVec)
		return cp
	}
	if s.embedder != nil {
		if dims := s.embedder.Dimensions(); dims > 0 {
			cp := make([]float32, dims)
			cp[0] = 1.0
			return cp
		}
	}
	return nil
}

func (s *Store) embedTextsLocked(ctx context.Context, texts [][]byte) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	vecs, err := s.embedder.EmbedBatch(ctx, texts)
	if err == nil {
		return vecs, nil
	}
	if !isOversizedEmbedError(err) {
		return nil, err
	}
	if len(texts) > 1 {
		mid := len(texts) / 2
		left, err := s.embedTextsLocked(ctx, texts[:mid])
		if err != nil {
			return nil, err
		}
		right, err := s.embedTextsLocked(ctx, texts[mid:])
		if err != nil {
			return nil, err
		}
		out := make([][]float32, 0, len(left)+len(right))
		out = append(out, left...)
		out = append(out, right...)
		return out, nil
	}
	vec, recErr := s.embedSingleOversizedLocked(ctx, texts[0], err)
	if recErr != nil {
		return nil, recErr
	}
	return [][]float32{vec}, nil
}

func (s *Store) embedSingleOversizedLocked(ctx context.Context, orig []byte, firstErr error) ([]float32, error) {
	origRunes := utf8.RuneCount(orig)
	curRunes := origRunes
	lastErr := firstErr

	for attempt := 1; attempt <= maxOversizedEmbedRetries && curRunes > minOversizedEmbedRunes; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		nextRunes := curRunes / 2
		if attempt == 1 {
			if gotTok, maxTok, ok := parseReportedTokenLimit(lastErr.Error()); ok {
				scaled := int(float64(curRunes) * (float64(maxTok) / float64(gotTok)) * 0.85)
				if scaled >= minOversizedEmbedRunes && scaled < curRunes {
					nextRunes = scaled
				}
			}
		}
		if nextRunes < minOversizedEmbedRunes {
			nextRunes = minOversizedEmbedRunes
		}
		if nextRunes >= curRunes {
			break
		}
		candidate := truncateUTF8Runes(orig, nextRunes)
		vecs, err := s.embedder.EmbedBatch(ctx, [][]byte{candidate})
		if err == nil && len(vecs) == 1 {
			log.Printf("treedb-repo-mcp: warning: truncated oversized embedding input from %d to %d runes (%d -> %d bytes) after embedder rejected input",
				origRunes, nextRunes, len(orig), len(candidate))
			return vecs[0], nil
		}
		if err == nil {
			return nil, firstErr
		}
		if !isOversizedEmbedError(err) {
			return nil, err
		}
		lastErr = err
		curRunes = nextRunes
	}

	ph := s.clonePlaceholderVec()
	if len(ph) == 0 {
		return nil, lastErr
	}
	log.Printf("treedb-repo-mcp: warning: embedding input (%d runes) still exceeded embedder limit after truncation retries; using placeholder vector: %v",
		origRunes, lastErr)
	return ph, nil
}
