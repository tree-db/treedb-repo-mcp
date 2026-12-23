package extract

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// OCRChildEnvVar is set to "1" in every CLI OCR harness subprocess and
	// checked on entry to prevent recursive self-invocation.
	OCRChildEnvVar = "TREEDB_PDF_OCR_CHILD"
	// OCRImageEnvVar holds the isolated temporary PNG path passed to the harness.
	OCRImageEnvVar = "TREEDB_PDF_OCR_IMAGE"
	// OCRPageEnvVar holds the 1-based page number passed to the harness.
	OCRPageEnvVar = "TREEDB_PDF_OCR_PAGE"

	maxHarnessStdoutBytes = 4 << 20  // 4 MiB per page
	maxOCRImageBytes      = 64 << 20 // 64 MiB max rendered page PNG
)

// HarnessPageOCR implements PageOCR for --pdf-ocr=cmd / --pdf-ocr-cmd,
// providing a zero-VRAM CLI escape hatch with mandatory recursion protection,
// isolated temporary working directory (never the workspace), safe positional
// parameter passing (no filename shell injection), and per-page timeouts.
type HarnessPageOCR struct {
	Command string        // shell command template; "{image}" is replaced with safely quoted "$1"
	Timeout time.Duration // per-page timeout (default DefaultOCRTimeout)
}

// Name returns the PageOCR backend identifier.
func (h *HarnessPageOCR) Name() string {
	return "ocr-harness"
}

// Version returns a deterministic version fingerprint incorporating a short
// SHA-256 of the configured command template so changing --pdf-ocr-cmd
// invalidates cached PDF extractions.
func (h *HarnessPageOCR) Version() string {
	cmd := ""
	if h != nil {
		cmd = strings.TrimSpace(h.Command)
	}
	sum := sha256.Sum256([]byte(cmd))
	return "ocr-harness-" + hex.EncodeToString(sum[:6])
}

func (h *HarnessPageOCR) effectiveTimeout() time.Duration {
	if h != nil && h.Timeout > 0 {
		return h.Timeout
	}
	return DefaultOCRTimeout
}

// OCRPage runs the configured CLI harness on a copy of imagePath inside a fresh
// isolated temp directory with TREEDB_PDF_OCR_CHILD=1 set.
func (h *HarnessPageOCR) OCRPage(ctx context.Context, imagePath string, pageNum int) (string, error) {
	// Mandatory recursion guard: refuse immediately if already running inside a harness child.
	if strings.TrimSpace(os.Getenv(OCRChildEnvVar)) == "1" {
		return "", ErrOCRRecursionGuard
	}
	if h == nil || strings.TrimSpace(h.Command) == "" {
		return "", fmt.Errorf("%w: empty pdf_ocr_cmd", ErrOCRTransient)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	srcPath := strings.TrimSpace(imagePath)
	if srcPath == "" {
		return "", fmt.Errorf("%w: page %d: empty image path", ErrOCRTransient, pageNum)
	}
	rawPNG, err := readBoundedOCRImage(srcPath)
	if err != nil {
		return "", fmt.Errorf("%w: page %d: %v", ErrOCRTransient, pageNum, err)
	}

	// Mandatory workspace isolation: create a fresh temp directory containing ONLY the page PNG.
	tmpDir, err := os.MkdirTemp("", "treedb-ocr-harness-*")
	if err != nil {
		return "", fmt.Errorf("%w: page %d: create isolated temp dir: %v", ErrOCRTransient, pageNum, err)
	}
	defer os.RemoveAll(tmpDir)

	if pageNum <= 0 {
		pageNum = 1
	}
	isolatedPNG := filepath.Join(tmpDir, fmt.Sprintf("page_%d.png", pageNum))
	if err := os.WriteFile(isolatedPNG, rawPNG, 0o600); err != nil {
		return "", fmt.Errorf("%w: page %d: write isolated PNG: %v", ErrOCRTransient, pageNum, err)
	}

	script := buildHarnessShellScript(strings.TrimSpace(h.Command))

	runCtx, cancel := context.WithTimeout(ctx, h.effectiveTimeout())
	defer cancel()

	// Pass isolatedPNG ($1) and 1-based page number ($2) strictly as positional
	// parameters (never interpolated into shell syntax).
	pageStr := strconv.Itoa(pageNum)
	cmd := exec.CommandContext(runCtx, "sh", "-c", script, "treedb-pdf-ocr-harness", isolatedPNG, pageStr)
	cmd.Dir = tmpDir
	configureHarnessProcAttr(cmd)
	cmd.WaitDelay = 250 * time.Millisecond
	cmd.Cancel = func() error {
		killHarnessProcessTree(cmd)
		return nil
	}
	cmd.Env = setEnvVars(os.Environ(), map[string]string{
		OCRChildEnvVar: "1",
		OCRImageEnvVar: isolatedPNG,
		OCRPageEnvVar:  pageStr,
	})

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("%w: page %d: harness stdout pipe: %v", ErrOCRTransient, pageNum, err)
	}
	stderr := &limitedBuffer{max: maxPDFToTextStderrBytes}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("%w: page %d: %w: start harness: %v", ErrOCRTransient, pageNum, ErrOCRUnavailable, err)
	}

	// Keep the cancellation watcher active until AFTER cmd.Wait() returns so
	// background descendants holding stderr open after stdout EOF still get
	// process-group SIGKILLed if the deadline expires during Wait().
	waitDone := make(chan struct{})
	cancelDone := make(chan struct{})
	go func() {
		defer close(cancelDone)
		select {
		case <-runCtx.Done():
			_ = stdoutPipe.Close()
			killHarnessProcessTree(cmd)
		case <-waitDone:
		}
	}()

	rawOut, readErr := io.ReadAll(io.LimitReader(stdoutPipe, maxHarnessStdoutBytes+1))
	overflowed := int64(len(rawOut)) > maxHarnessStdoutBytes
	if overflowed {
		killHarnessProcessTree(cmd)
	}
	waitErr := cmd.Wait()
	close(waitDone)
	<-cancelDone

	if runCtx.Err() != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("%w: page %d: harness timed out after %s: %w", ErrOCRTransient, pageNum, h.effectiveTimeout(), context.DeadlineExceeded)
	}
	if overflowed {
		return "", fmt.Errorf("%w: page %d: harness stdout exceeded %d-byte limit", ErrOCRTransient, pageNum, maxHarnessStdoutBytes)
	}
	if readErr != nil {
		return "", fmt.Errorf("%w: page %d: read harness output: %v", ErrOCRTransient, pageNum, readErr)
	}
	if waitErr != nil {
		// The shell's "not executable" and "not found": no page can work.
		if code := cmd.ProcessState.ExitCode(); code == 126 || code == 127 {
			waitErr = fmt.Errorf("%w: %w", ErrOCRUnavailable, waitErr)
		}
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("%w: page %d: harness failed (%w): %s", ErrOCRTransient, pageNum, waitErr, msg)
		}
		return "", fmt.Errorf("%w: page %d: harness failed: %w", ErrOCRTransient, pageNum, waitErr)
	}

	// Exit 0 with empty stdout is valid for blank or pure-illustration pages;
	// return ("", nil) so the caller preserves any existing digital text and
	// continues indexing the remaining pages.
	return strings.TrimSpace(string(rawOut)), nil
}

// readBoundedOCRImage reads a rendered page. An unusable image wraps
// ErrOCRPageFailed; a failed read does not, because it may work later.
func readBoundedOCRImage(imgPath string) ([]byte, error) {
	f, err := os.Open(imgPath)
	if err != nil {
		return nil, fmt.Errorf("read image: %v", err)
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxOCRImageBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read image: %v", err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: empty PNG image", ErrOCRPageFailed)
	}
	if int64(len(raw)) > maxOCRImageBytes {
		return nil, fmt.Errorf("%w: PNG image exceeded %d-byte limit", ErrOCRPageFailed, maxOCRImageBytes)
	}
	return raw, nil
}

// buildHarnessShellScript replaces {image}/{{image}} and {page}/{{page}}
// placeholders (quoted or unquoted) with safely double-quoted positional
// parameters "$1" and "$2", or appends "$1" when no image placeholder is
// present so filenames are never shell-interpolated.
func buildHarnessShellScript(tmpl string) string {
	hasImage := strings.Contains(tmpl, "{{image}}") || strings.Contains(tmpl, "{image}")
	s := tmpl
	for _, tok := range []string{`"{{image}}"`, `'{{image}}'`, `{{image}}`, `"{image}"`, `'{image}'`, `{image}`} {
		s = strings.ReplaceAll(s, tok, `"$1"`)
	}
	for _, tok := range []string{`"{{page}}"`, `'{{page}}'`, `{{page}}`, `"{page}"`, `'{page}'`, `{page}`} {
		s = strings.ReplaceAll(s, tok, `"$2"`)
	}
	if !hasImage {
		s += ` "$1"`
	}
	return s
}

func setEnvVars(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	seen := make(map[string]struct{}, len(overrides))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok {
			if val, replace := overrides[k]; replace {
				out = append(out, k+"="+val)
				seen[k] = struct{}{}
				continue
			}
		}
		out = append(out, entry)
	}
	for k, val := range overrides {
		if _, ok := seen[k]; !ok {
			out = append(out, k+"="+val)
		}
	}
	return out
}
