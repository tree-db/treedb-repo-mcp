package extract

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/localembed"
)

const (
	// LightOnOCRVerbatimPrompt is the verbatim page-transcription prompt used
	// with LightOnOCR-3-0.8B on managed llama-server (with thinking disabled).
	LightOnOCRVerbatimPrompt = "Transcribe all text, tables (HTML or Markdown), and mathematical equations (LaTeX) from this page verbatim. Output ONLY the exact page transcription, never summarize or describe the page."

	defaultLlamaOCRMaxRespBytes     = 16 << 20         // 16 MiB
	defaultLlamaOCRProvisionTimeout = 30 * time.Minute // bounded one-time download/boot deadline

	// llamaOCRMaxTokens bounds the output of one page. A dense page needs about
	// 2,500 tokens; a model that never stops is cut off here instead of running
	// until its context is full.
	llamaOCRMaxTokens = 4096
)

// llamaOCRRetryDelays are the waits before the second and third attempt at one
// page after a server or connection error.
var llamaOCRRetryDelays = []time.Duration{500 * time.Millisecond, 2 * time.Second}

// LlamaPageOCR implements PageOCR by calling loopback POST /v1/chat/completions
// on a managed LightOnOCR-3-0.8B llama-server instance (or an injected test
// endpoint). Construction is zero-cost and NEVER wakes llama-server; the server
// is only started lazily on the first OCRPage call. Timeout (--pdf-ocr-timeout)
// bounds per-page inference, while one-time model provisioning/boot uses a
// bounded 30-minute download deadline derived from the parent context.
type LlamaPageOCR struct {
	EndpointURL string              // optional explicit base URL (e.g. httptest.Server)
	Manager     *localembed.Manager // optional manager override (defaults to DefaultManager lazily)
	Spec        localembed.Spec     // optional spec override (defaults to DefaultLightOnOCRSpec)
	Timeout     time.Duration       // timeout of one request (default DefaultOCRTimeout)
	HTTPClient  *http.Client        // optional HTTP client override
	RetryDelays []time.Duration     // optional waits between attempts (default 0.5s, 2s)
	Prompt      string              // optional prompt override (default LightOnOCRVerbatimPrompt)
}

func (*LlamaPageOCR) managesOwnTimeout() bool { return true }

// Name returns the PageOCR backend identifier.
func (o *LlamaPageOCR) Name() string {
	return "lightonocr-llama"
}

// Version returns the pinned model/backend version fingerprint, including a
// deterministic short hash suffix whenever a non-default model or prompt is
// configured so prompt/model overrides invalidate cached OCR extractions.
func (o *LlamaPageOCR) Version() string {
	base := localembed.LightOnOCR3Version
	if o == nil {
		return base
	}
	if p := strings.TrimSpace(o.Spec.Preset); p != "" && p != localembed.LightOnOCR3Preset {
		base = p
	}
	customModel := strings.TrimSpace(o.Spec.Model)
	if customModel == localembed.LightOnOCR3Model {
		customModel = ""
	}
	customPrompt := strings.TrimSpace(o.Prompt)
	if customPrompt == LightOnOCRVerbatimPrompt {
		customPrompt = ""
	}
	if customModel == "" && customPrompt == "" {
		return base
	}
	sum := sha256.Sum256([]byte(customModel + "\x00" + customPrompt))
	return base + "-" + hex.EncodeToString(sum[:6])
}

func (o *LlamaPageOCR) effectiveSpec() localembed.Spec {
	if o == nil || (strings.TrimSpace(o.Spec.Model) == "" && strings.TrimSpace(o.Spec.ArtifactFile) == "") {
		return localembed.DefaultLightOnOCRSpec("")
	}
	spec := o.Spec
	if strings.TrimSpace(spec.ServerMode) == "" {
		spec.ServerMode = localembed.ServerModeChat
	}
	if spec.IdleTTL <= 0 {
		spec.IdleTTL = localembed.DefaultIdleTTL
	}
	return spec
}

func (o *LlamaPageOCR) effectiveTimeout() time.Duration {
	if o != nil && o.Timeout > 0 {
		return o.Timeout
	}
	return DefaultOCRTimeout
}

func (o *LlamaPageOCR) effectivePrompt() string {
	if o != nil && strings.TrimSpace(o.Prompt) != "" {
		return o.Prompt
	}
	return LightOnOCRVerbatimPrompt
}

func (o *LlamaPageOCR) effectiveHTTPClient() *http.Client {
	if o != nil && o.HTTPClient != nil {
		return o.HTTPClient
	}
	return http.DefaultClient
}

func (o *LlamaPageOCR) effectiveRetryDelays() []time.Duration {
	if o != nil && o.RetryDelays != nil {
		return o.RetryDelays
	}
	return llamaOCRRetryDelays
}

// llamaOCROutcome says what one failed request means for the page.
type llamaOCROutcome int

const (
	llamaOCRPageFault   llamaOCROutcome = iota // this page cannot be read; asking again changes nothing
	llamaOCRTimeout                            // no answer in time; the model may be repeating itself
	llamaOCRServerError                        // the server answered with an error that may pass
	llamaOCRNoServer                           // the server did not answer; may pass (restart, loading)
	llamaOCRNoStart                            // the server could not be started; do not start it again for this page
	llamaOCRCutOff                             // output hit the token limit; other sampling may help
	llamaOCREmpty                              // no text; other sampling may help
)

type llamaOCRError struct {
	outcome llamaOCROutcome
	err     error
}

func (e *llamaOCRError) Error() string { return e.err.Error() }
func (e *llamaOCRError) Unwrap() error { return e.err }

// OCRPage reads imagePath (PNG) and transcribes it through POST
// /v1/chat/completions. Server and connection errors are retried after
// RetryDelays; a late, cut-off or empty transcription is retried once with
// slightly different sampling, because the first request is deterministic. No text
// both times is "" if the image is blank and a failed page if it is not. Failures wrap
// ErrOCRTransient, plus ErrOCRPageFailed if asking later cannot help, or
// ErrOCRUnavailable if the backend is down; cancellation of ctx is returned as it
// is.
func (o *LlamaPageOCR) OCRPage(ctx context.Context, imagePath string, pageNum int) (string, error) {
	if o == nil {
		return "", fmt.Errorf("%w: nil LlamaPageOCR", ErrOCRTransient)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	pageErr := func(kind error, err error) error {
		return fmt.Errorf("%w: page %d: %w: %w", ErrOCRTransient, pageNum, kind, err)
	}
	mayWorkLater := func(err error) error {
		return fmt.Errorf("%w: page %d: %w", ErrOCRTransient, pageNum, err)
	}
	imgPath := strings.TrimSpace(imagePath)
	if imgPath == "" {
		return "", pageErr(ErrOCRPageFailed, errors.New("empty image path"))
	}
	rawPNG, err := readBoundedOCRImage(imgPath)
	if err != nil {
		return "", mayWorkLater(err)
	}
	dataURL := ocrImageDataURL(rawPNG)

	delays := o.effectiveRetryDelays()
	var normal *llamaOCRError // why the normal request was given up for the altered one
	for retries := 0; ; {
		reqBody, err := o.encodeRequest(dataURL, normal != nil, llamaOCRMaxTokens)
		if err != nil {
			return "", pageErr(ErrOCRPageFailed, fmt.Errorf("encode chat request: %w", err))
		}
		text, err := o.requestPage(ctx, reqBody)
		if err == nil {
			return text, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		oe := &llamaOCRError{llamaOCRPageFault, err}
		errors.As(err, &oe)
		if oe.outcome == llamaOCREmpty && normal != nil {
			if isBlankPNG(rawPNG) {
				return "", nil
			}
			// The page has content, so the first failure stands.
			oe, err = normal, normal
		}
		switch outcome := oe.outcome; outcome {
		case llamaOCRCutOff, llamaOCREmpty, llamaOCRTimeout:
			if normal == nil {
				normal = oe
				continue
			}
			if outcome == llamaOCRTimeout {
				return "", mayWorkLater(err)
			}
			return "", pageErr(ErrOCRPageFailed, err)
		case llamaOCRServerError, llamaOCRNoServer:
			if retries < len(delays) {
				if err := waitOCRRetry(ctx, delays[retries]); err != nil {
					return "", err
				}
				retries++
				continue
			}
			if outcome == llamaOCRNoServer {
				return "", pageErr(ErrOCRUnavailable, err)
			}
			return "", mayWorkLater(err)
		case llamaOCRNoStart:
			return "", pageErr(ErrOCRUnavailable, err)
		default:
			return "", pageErr(ErrOCRPageFailed, err)
		}
	}
}

// CheckBackend asks the server, started if needed, to read a blank page of normal
// size. That takes as much memory as a real page, unlike a health request.
func (o *LlamaPageOCR) CheckBackend(ctx context.Context, cause error) error {
	var oe *llamaOCRError
	if errors.As(cause, &oe) && oe.outcome == llamaOCRNoStart {
		return cause // it was just tried
	}
	blank, err := blankOCRPage()
	if err != nil {
		return err
	}
	reqBody, err := o.encodeRequest(blank, false, 16)
	if err != nil {
		return err
	}
	delays := o.effectiveRetryDelays()
	for retries := 0; ; retries++ {
		_, err := o.requestPage(ctx, reqBody)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !errors.As(err, &oe) {
			return err
		}
		switch oe.outcome {
		case llamaOCREmpty, llamaOCRCutOff, llamaOCRPageFault:
			return nil // it answered
		case llamaOCRNoServer:
			// The crashed process may not be known as ended yet.
			if retries < len(delays) {
				if err := waitOCRRetry(ctx, delays[retries]); err != nil {
					return err
				}
				continue
			}
		}
		return err
	}
}

// blankOCRPage is a white A4 page at DefaultOCRDPI as a data URL.
var blankOCRPage = sync.OnceValues(func() (string, error) {
	img := image.NewGray(image.Rect(0, 0, DefaultOCRDPI*827/100, DefaultOCRDPI*1169/100))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return "", err
	}
	return ocrImageDataURL(buf.Bytes()), nil
})

func ocrImageDataURL(rawPNG []byte) string {
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(rawPNG)
}

func waitOCRRetry(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// withEndpoint calls fn with the fixed endpoint or with the managed server.
func (o *LlamaPageOCR) withEndpoint(ctx context.Context, fn func(baseURL string) error) error {
	if ep := strings.TrimSpace(o.EndpointURL); ep != "" {
		return fn(ep)
	}
	mgr := o.Manager
	if mgr == nil {
		mgr = localembed.DefaultManager()
	}
	spec := o.effectiveSpec()
	spec.StartTimeout = defaultLlamaOCRProvisionTimeout
	return mgr.WithEndpoint(ctx, spec, fn)
}

// isBlankPNG reports whether the image has one brightness apart from a few specks
// (21 pixels on an A4 page at 150 dpi; a single small digit has about 30). In
// doubt it is not blank.
func isBlankPNG(raw []byte) bool {
	cfg, err := png.DecodeConfig(bytes.NewReader(raw))
	if err != nil || int64(cfg.Width)*int64(cfg.Height) > 64<<20 {
		return false
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return false
	}
	var levels [256]int
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c := img.At(x, y)
			if _, _, _, alpha := c.RGBA(); alpha != 0xffff {
				return false
			}
			levels[color.GrayModel.Convert(c).(color.Gray).Y]++
		}
	}
	paper := 0
	for level, n := range levels {
		if n > levels[paper] {
			paper = level
		}
	}
	other := 0
	for level, n := range levels {
		if level < paper-32 || level > paper+32 {
			other += n
		}
	}
	return other <= b.Dx()*b.Dy()/100000
}

// encodeRequest builds the chat request. The normal request is deterministic;
// altered adds a little randomness and a repetition penalty.
func (o *LlamaPageOCR) encodeRequest(dataURL string, altered bool, maxTokens int) ([]byte, error) {
	modelName := strings.TrimSpace(o.effectiveSpec().Model)
	if modelName == "" {
		modelName = localembed.LightOnOCR3Model
	}
	payload := map[string]any{
		"model":       modelName,
		"temperature": 0,
		"max_tokens":  maxTokens,
		"messages": []map[string]any{
			{
				"role": "user",
				"content": []map[string]any{
					{
						"type": "image_url",
						"image_url": map[string]any{
							"url": dataURL,
						},
					},
					{
						"type": "text",
						"text": o.effectivePrompt(),
					},
				},
			},
		},
	}
	if altered {
		payload["temperature"] = 0.2
		payload["repeat_penalty"] = 1.1
	}
	return jsoncodec.Marshal(payload)
}

// requestPage makes one attempt, starting the managed server if needed.
func (o *LlamaPageOCR) requestPage(ctx context.Context, reqBody []byte) (string, error) {
	var text string
	reached := false
	err := o.withEndpoint(ctx, func(baseURL string) error {
		reached = true
		var postErr error
		text, postErr = o.postPage(ctx, baseURL, reqBody)
		return postErr
	})
	if err != nil && !reached {
		return "", &llamaOCRError{llamaOCRNoStart, err}
	}
	return text, err
}

// postPage sends one request to a running server.
func (o *LlamaPageOCR) postPage(ctx context.Context, baseURL string, reqBody []byte) (string, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if !strings.HasSuffix(endpoint, "/v1/chat/completions") {
		endpoint += "/v1/chat/completions"
	}
	// The per-page timeout covers only this request. One-time model downloads,
	// server start and waiting for a free slot are governed by the parent context.
	reqCtx, cancel := context.WithTimeout(ctx, o.effectiveTimeout())
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return "", &llamaOCRError{llamaOCRPageFault, fmt.Errorf("build request: %w", err)}
	}
	req.Header.Set("Content-Type", "application/json")

	connErr := func(what string, err error) error {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return &llamaOCRError{llamaOCRTimeout, fmt.Errorf("%s: no answer within %s: %w", what, o.effectiveTimeout(), context.DeadlineExceeded)}
		}
		return &llamaOCRError{llamaOCRNoServer, fmt.Errorf("%s: %w", what, err)}
	}
	resp, err := o.effectiveHTTPClient().Do(req)
	if err != nil {
		return "", connErr("POST "+endpoint, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		outcome := llamaOCRPageFault
		switch {
		case resp.StatusCode == http.StatusServiceUnavailable:
			outcome = llamaOCRNoServer
		case resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests:
			outcome = llamaOCRServerError
		}
		return "", &llamaOCRError{outcome, fmt.Errorf("HTTP %d from /v1/chat/completions: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))}
	}
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, defaultLlamaOCRMaxRespBytes+1))
	if err != nil {
		return "", connErr("read response", err)
	}
	if len(rawResp) > defaultLlamaOCRMaxRespBytes {
		return "", &llamaOCRError{llamaOCRPageFault, fmt.Errorf("/v1/chat/completions response exceeded %d-byte limit", defaultLlamaOCRMaxRespBytes)}
	}
	decoded, finishReason, err := decodeChatCompletionContent(bytes.TrimSpace(rawResp))
	if err != nil {
		return "", &llamaOCRError{llamaOCRPageFault, fmt.Errorf("decode response: %w", err)}
	}
	if strings.EqualFold(strings.TrimSpace(finishReason), "length") {
		return "", &llamaOCRError{llamaOCRCutOff, errors.New("truncated OCR completion (finish_reason=length)")}
	}
	decoded = strings.TrimSpace(stripEmptyThinkWrapper(decoded))
	if decoded == "" {
		return "", &llamaOCRError{llamaOCREmpty, errors.New("empty transcription from /v1/chat/completions")}
	}
	return decoded, nil
}

// stripEmptyThinkWrapper removes a leading empty <think>...</think> block that
// llama-server chat templates can emit even when --reasoning-budget 0 is set.
func stripEmptyThinkWrapper(s string) string {
	trimmed := strings.TrimSpace(s)
	const openTag = "<think>"
	const closeTag = "</think>"
	if len(trimmed) < len(openTag) || !strings.EqualFold(trimmed[:len(openTag)], openTag) {
		return s
	}
	rest := strings.TrimLeftFunc(trimmed[len(openTag):], unicode.IsSpace)
	if len(rest) < len(closeTag) || !strings.EqualFold(rest[:len(closeTag)], closeTag) {
		return s
	}
	return strings.TrimSpace(rest[len(closeTag):])
}

// decodeChatCompletionContent extracts choices[0].message.content and
// choices[0].finish_reason from an OpenAI-compatible /v1/chat/completions JSON
// payload using buger/jsonparser.
func decodeChatCompletionContent(raw []byte) (string, string, error) {
	var content string
	var finishReason string
	var foundChoice bool
	var scratch []byte

	err := jsoncodec.DecodeObjectStrict(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) != "choices" {
			return nil
		}
		if dt == jsonparser.Null {
			return nil
		}
		if dt != jsonparser.Array {
			return fmt.Errorf("expected choices array, got %s", dt)
		}
		return jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
			if foundChoice {
				return nil
			}
			if edt != jsonparser.Object {
				return fmt.Errorf("expected choice object, got %s", edt)
			}
			var choiceHasContent bool
			cErr := jsoncodec.DecodeObject(elem, func(ck, cv []byte, cdt jsonparser.ValueType) error {
				switch string(ck) {
				case "finish_reason":
					if cdt == jsonparser.String {
						var frErr error
						finishReason, frErr = jsoncodec.String(cv, cdt, &scratch)
						return frErr
					}
					return nil
				case "message":
					if cdt != jsonparser.Object {
						return nil
					}
					return jsoncodec.DecodeObject(cv, func(mk, mv []byte, mdt jsonparser.ValueType) error {
						if string(mk) != "content" {
							return nil
						}
						switch mdt {
						case jsonparser.String:
							s, sErr := jsoncodec.String(mv, mdt, &scratch)
							if sErr != nil {
								return sErr
							}
							content = s
							choiceHasContent = true
						case jsonparser.Array:
							var parts []string
							if aErr := jsoncodec.DecodeArray(mv, func(pe []byte, pdt jsonparser.ValueType) error {
								if pdt == jsonparser.String {
									s, sErr := jsoncodec.String(pe, pdt, &scratch)
									if sErr != nil {
										return sErr
									}
									if s != "" {
										parts = append(parts, s)
									}
									return nil
								}
								if pdt != jsonparser.Object {
									return nil
								}
								var partText string
								if pErr := jsoncodec.DecodeObject(pe, func(pk, pv []byte, pvdt jsonparser.ValueType) error {
									if string(pk) == "text" && pvdt == jsonparser.String {
										var tErr error
										partText, tErr = jsoncodec.String(pv, pvdt, &scratch)
										return tErr
									}
									return nil
								}); pErr != nil {
									return pErr
								}
								if partText != "" {
									parts = append(parts, partText)
								}
								return nil
							}); aErr != nil {
								return aErr
							}
							content = strings.Join(parts, "\n")
							choiceHasContent = true
						case jsonparser.Null:
							choiceHasContent = true
						default:
							return fmt.Errorf("unexpected message.content type %s", mdt)
						}
						return nil
					})
				}
				return nil
			})
			if cErr != nil {
				return cErr
			}
			if choiceHasContent {
				foundChoice = true
			}
			return nil
		})
	})
	if err != nil {
		return "", "", err
	}
	if !foundChoice {
		return "", "", fmt.Errorf("response missing choices[0].message.content")
	}
	return content, finishReason, nil
}
