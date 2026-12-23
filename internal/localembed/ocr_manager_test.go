package localembed

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDefaultLightOnOCRSpecPinsAndCLIArgs(t *testing.T) {
	spec := DefaultLightOnOCRSpec("/tmp/cache-dir")

	if spec.Preset != LightOnOCR3Preset {
		t.Fatalf("Preset = %q, want %q", spec.Preset, LightOnOCR3Preset)
	}
	if spec.HuggingFaceRepo != "prithivMLmods/LightOnOCR-3-0.8B-GGUF" {
		t.Fatalf("HuggingFaceRepo = %q", spec.HuggingFaceRepo)
	}
	if spec.ArtifactFile != "LightOnOCR-3-0.8B.Q4_K_M.gguf" {
		t.Fatalf("ArtifactFile = %q", spec.ArtifactFile)
	}
	if spec.ExpectedSHA256 != "290ba9b31716a00dc1cbe1555a2776109f21ae3f4f5c177a2b543c9bc3eab12a" || len(spec.ExpectedSHA256) != 64 {
		t.Fatalf("unexpected Q4_K_M ExpectedSHA256 = %q", spec.ExpectedSHA256)
	}
	if spec.MMProjFilename != "LightOnOCR-3-0.8B.mmproj-bf16.gguf" {
		t.Fatalf("MMProjFilename = %q", spec.MMProjFilename)
	}
	if spec.MMProjSHA256 != "23f0d5dba9b7ef73f760e6870826e72d265a8938fdb975ed3b751853f496ac06" || len(spec.MMProjSHA256) != 64 {
		t.Fatalf("unexpected mmproj-bf16 MMProjSHA256 = %q", spec.MMProjSHA256)
	}
	if spec.ServerMode != ServerModeChat {
		t.Fatalf("ServerMode = %q, want %q", spec.ServerMode, ServerModeChat)
	}
	if spec.IdleTTL != DefaultIdleTTL {
		t.Fatalf("IdleTTL = %v, want %v", spec.IdleTTL, DefaultIdleTTL)
	}

	args := buildLlamaServerArgs("/models/LightOnOCR-3-0.8B.Q4_K_M.gguf", "/models/LightOnOCR-3-0.8B.mmproj-bf16.gguf", 18080, spec)
	assertHasPair := func(flag, val string) {
		t.Helper()
		for i := 0; i < len(args)-1; i++ {
			if args[i] == flag && args[i+1] == val {
				return
			}
		}
		t.Fatalf("expected %s %s in args: %v", flag, val, args)
	}
	assertHasPair("-m", "/models/LightOnOCR-3-0.8B.Q4_K_M.gguf")
	assertHasPair("--mmproj", "/models/LightOnOCR-3-0.8B.mmproj-bf16.gguf")
	assertHasPair("--reasoning-format", "none")
	assertHasPair("--reasoning-budget", "0")
	// Every slot gets the full 8192 tokens of its own: a shared cache makes pages
	// that are read at the same time fail with "Context size has been exceeded".
	assertHasPair("-c", "32768")
	assertHasPair("--parallel", "4")
	if !slices.Contains(args, "--no-kv-unified") {
		t.Fatalf("expected --no-kv-unified in args: %v", args)
	}
	assertHasPair("--host", "127.0.0.1")
	assertHasPair("--port", "18080")

	for _, forbidden := range []string{"--embedding", "--embeddings", "--pooling"} {
		if slices.Contains(args, forbidden) {
			t.Fatalf("chat/vision OCR llama-server args must NOT contain %q: %v", forbidden, args)
		}
	}

	// Verify existing embedding specs stay 100% unchanged.
	useGPU := false
	embSpec := Spec{
		Preset:        "qwen3-0.6b",
		Model:         "qwen3.gguf",
		ArtifactFile:  "qwen3.gguf",
		Pooling:       "last",
		ContextTokens: 4096,
		UseGPU:        &useGPU,
	}
	embArgs := buildLlamaServerArgs("/models/qwen3.gguf", "", 18081, embSpec)
	if !slices.Contains(embArgs, "--embedding") {
		t.Fatalf("embedding spec must contain --embedding: %v", embArgs)
	}
	if !slices.Contains(embArgs, "--pooling") || !slices.Contains(embArgs, "last") {
		t.Fatalf("embedding spec must contain --pooling last: %v", embArgs)
	}
	for _, unexpected := range []string{"--mmproj", "--reasoning-format", "--reasoning-budget", "--parallel", "--no-kv-unified"} {
		if slices.Contains(embArgs, unexpected) {
			t.Fatalf("embedding spec must NOT contain %q: %v", unexpected, embArgs)
		}
	}
}

func TestManagerOCRChatModeLifecycleAndIdleSleep(t *testing.T) {
	tmp := t.TempDir()
	argsFile := filepath.Join(tmp, "captured_args.txt")

	script := `#!/usr/bin/env python3
import http.server, json, signal, sys

with open(` + `"` + argsFile + `"` + `, "w") as f:
    f.write("\n".join(sys.argv[1:]))

port = 0
for i, a in enumerate(sys.argv):
    if a == "--port" and i + 1 < len(sys.argv):
        port = int(sys.argv[i + 1])

class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass
    def do_GET(self):
        if self.path == "/health":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b'{"status":"ok"}')
        else:
            self.send_response(404)
            self.end_headers()
    def do_POST(self):
        if self.path == "/v1/chat/completions":
            n = int(self.headers.get("Content-Length", "0"))
            _ = self.rfile.read(n)
            out = json.dumps({"choices": [{"message": {"content": "transcribed"}}]}).encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(out)))
            self.end_headers()
            self.wfile.write(out)
        else:
            self.send_response(404)
            self.end_headers()

srv = http.server.HTTPServer(("127.0.0.1", port), H)
def stop(*_):
    sys.exit(0)
signal.signal(signal.SIGTERM, stop)
srv.serve_forever()
`
	fakeBin := filepath.Join(tmp, "fake-llama-ocr")
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(tmp, "LightOnOCR-3-0.8B.Q4_K_M.gguf")
	mmprojPath := filepath.Join(tmp, "LightOnOCR-3-0.8B.mmproj-bf16.gguf")
	if err := os.WriteFile(modelPath, []byte("gguf-model"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mmprojPath, []byte("gguf-mmproj"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TREEDB_LLAMA_SERVER_BIN", fakeBin)

	mgr := NewManager()
	defer mgr.Shutdown()

	useGPU := false
	spec := DefaultLightOnOCRSpec(tmp)
	spec.ArtifactFile = modelPath
	spec.MMProjFilename = mmprojPath
	spec.IdleTTL = 250 * time.Millisecond
	spec.UseGPU = &useGPU

	if st := mgr.Status(); len(st) != 0 {
		t.Fatalf("expected 0 instances before first WithEndpoint, got %+v", st)
	}

	var gotBaseURL string
	if err := mgr.WithEndpoint(context.Background(), spec, func(baseURL string) error {
		gotBaseURL = baseURL
		resp, err := http.Get(baseURL + "/health")
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		return nil
	}); err != nil {
		t.Fatalf("WithEndpoint: %v", err)
	}
	if !strings.HasPrefix(gotBaseURL, "http://127.0.0.1:") {
		t.Fatalf("unexpected baseURL %q", gotBaseURL)
	}

	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read captured args: %v", err)
	}
	argLines := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	if !slices.Contains(argLines, "--mmproj") || !slices.Contains(argLines, mmprojPath) {
		t.Fatalf("expected --mmproj %s in child args: %v", mmprojPath, argLines)
	}
	if !slices.Contains(argLines, "--reasoning-format") || !slices.Contains(argLines, "none") ||
		!slices.Contains(argLines, "--reasoning-budget") || !slices.Contains(argLines, "0") {
		t.Fatalf("expected --reasoning-format none --reasoning-budget 0 in child args: %v", argLines)
	}
	if slices.Contains(argLines, "--embedding") || slices.Contains(argLines, "--embeddings") {
		t.Fatalf("OCR child must NOT receive --embedding: %v", argLines)
	}

	// Wait for idle auto-sleep to 0 MB VRAM / sleeping state.
	deadline := time.Now().Add(3 * time.Second)
	var st []InstanceStatus
	for time.Now().Before(deadline) {
		st = mgr.Status()
		if len(st) == 1 && st[0].State == "sleeping" && st[0].PID == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(st) != 1 || st[0].State != "sleeping" || st[0].PID != 0 {
		t.Fatalf("expected OCR llama-server to auto-sleep, got %+v", st)
	}
}

func TestEnsureArtifactExplicitURLAndSHA256Pin(t *testing.T) {
	payload := []byte("fake-mmproj-weights-payload")
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	// Mismatched SHA-256 fails closed.
	if _, err := EnsureArtifact(context.Background(), cacheDir, "", "proj.gguf", srv.URL+"/proj.gguf", strings.Repeat("0", 64)); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 mismatch error, got %v", err)
	}
	// Matching SHA-256 caches cleanly.
	dst, err := EnsureArtifact(context.Background(), cacheDir, "", "proj.gguf", srv.URL+"/proj.gguf", wantSHA)
	if err != nil {
		t.Fatalf("EnsureArtifact valid SHA-256: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("cached artifact mismatch: err=%v got=%q", err, string(got))
	}
}

func TestPinnedLinuxVulkanLlamaAssets(t *testing.T) {
	for _, key := range []string{"linux/amd64-vulkan", "linux/arm64-vulkan"} {
		spec, ok := pinnedLlamaAssets[key]
		if !ok {
			t.Fatalf("missing pinnedLlamaAssets[%q]", key)
		}
		if !strings.Contains(spec.Filename, "vulkan") {
			t.Fatalf("pinnedLlamaAssets[%q].Filename = %q, want vulkan", key, spec.Filename)
		}
		if len(spec.SHA256) != 64 {
			t.Fatalf("pinnedLlamaAssets[%q].SHA256 len = %d, want 64", key, len(spec.SHA256))
		}
	}
	t.Setenv("TREEDB_LLAMA_CPU_ONLY", "1")
	if hasLinuxVulkanGPU() {
		t.Fatalf("expected TREEDB_LLAMA_CPU_ONLY=1 to disable hasLinuxVulkanGPU")
	}
}

func TestManagerStatusReportsServerModeAndBackendWithoutWaking(t *testing.T) {
	mgr := NewManager()
	defer mgr.Shutdown()

	useCPU := false
	ocrSpec := DefaultLightOnOCRSpec(t.TempDir())
	ocrSpec.UseGPU = &useCPU
	embedSpec := Spec{
		Preset:     "qwen3-0.6b",
		Model:      "Qwen3-Embedding-0.6B-Q8_0.gguf",
		ServerMode: ServerModeEmbedding,
		UseGPU:     &useCPU,
		IdleTTL:    DefaultIdleTTL,
	}

	// Register instances without starting them (sleeping state).
	_ = mgr.getOrCreate(ocrSpec)
	_ = mgr.getOrCreate(embedSpec)

	statuses := mgr.Status()
	if len(statuses) != 2 {
		t.Fatalf("expected 2 statuses, got %+v", statuses)
	}
	byMode := map[string]InstanceStatus{}
	for _, st := range statuses {
		byMode[st.ServerMode] = st
		if st.State != "sleeping" || st.WakeCount != 0 || st.PID != 0 {
			t.Fatalf("Status() must be strictly read-only and never wake sleeping server: %+v", st)
		}
		if st.Backend != "cpu" {
			t.Fatalf("expected cpu backend when UseGPU=false, got %+v", st)
		}
	}
	if byMode[ServerModeChat].Preset != LightOnOCR3Preset {
		t.Fatalf("expected chat server_mode for LightOnOCR-3, got %+v", byMode)
	}
	if byMode[ServerModeEmbedding].Preset != "qwen3-0.6b" {
		t.Fatalf("expected embedding server_mode for qwen3-0.6b, got %+v", byMode)
	}
}

// TestWithEndpointAdmitsParallelSlots checks that one server never gets more
// requests at once than it has slots, and that a waiting caller can leave.
func TestWithEndpointAdmitsParallelSlots(t *testing.T) {
	mgr := NewManager()
	spec := DefaultLightOnOCRSpec(t.TempDir())
	spec.ParallelSlots = 2
	// Stand in for a running child so that no process is needed.
	inst := mgr.getOrCreate(spec)
	inst.cmd, inst.baseURL = &exec.Cmd{}, "http://127.0.0.1:1"

	started := make(chan struct{}, 6)
	release := make(chan struct{})
	var now, most atomic.Int32
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := mgr.WithEndpoint(context.Background(), spec, func(string) error {
				n := now.Add(1)
				for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
				}
				started <- struct{}{}
				<-release
				now.Add(-1)
				return nil
			}); err != nil {
				t.Error(err)
			}
		}()
	}
	<-started
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := mgr.WithEndpoint(ctx, spec, func(string) error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting caller got %v, want its own deadline", err)
	}
	// The start limit begins only once a slot is held: queueing is no failed start.
	queued := spec
	queued.StartTimeout = time.Millisecond
	early := make(chan error, 1)
	go func() {
		early <- mgr.WithEndpoint(context.Background(), queued, func(string) error { return nil })
	}()
	select {
	case err := <-early:
		t.Fatalf("queued caller returned early: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	wg.Wait()
	if err := <-early; err != nil {
		t.Fatalf("queued caller: %v", err)
	}
	if most.Load() != 2 {
		t.Fatalf("%d requests at once, want 2", most.Load())
	}
	inst.mu.Lock()
	if inst.inFlight != 0 {
		t.Errorf("%d requests still counted", inst.inFlight)
	}
	inst.idleTimer.Stop()
	inst.cmd = nil
	inst.mu.Unlock()

	if one := (Spec{ServerMode: ServerModeChat, ParallelSlots: 1}); one.instanceKey() == (Spec{ServerMode: ServerModeChat, ParallelSlots: 2}).instanceKey() {
		t.Error("servers with different slot counts share a key")
	}
	if (Spec{ParallelSlots: 3}).effectiveParallelSlots() != 0 {
		t.Error("embedding servers must keep the server default")
	}
}

// TestWithEndpointFreesSlot: neither a server that never becomes ready nor a
// panic in fn may cost a slot, and the start limit ends the wait for the former.
func TestWithEndpointFreesSlot(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "llama-server")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	weights := filepath.Join(dir, "weights.gguf")
	if err := os.WriteFile(weights, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TREEDB_LLAMA_SERVER_BIN", bin)
	mgr := NewManager()
	defer mgr.Shutdown()
	spec := DefaultLightOnOCRSpec(dir)
	spec.ArtifactFile, spec.ExpectedSHA256 = weights, ""
	spec.MMProjFilename, spec.MMProjSHA256 = weights, ""
	spec.ParallelSlots = 1
	spec.StartTimeout = 300 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := mgr.WithEndpoint(ctx, spec, func(string) error { return nil }); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("server that never becomes ready: %v (caller: %v), want the start limit", err, ctx.Err())
	}

	inst := mgr.getOrCreate(spec)
	// While another caller starts the server, a waiting one still keeps its limit
	// and can be cancelled.
	inst.mu.Lock()
	inst.starting = true
	inst.mu.Unlock()
	if err := mgr.WithEndpoint(ctx, spec, func(string) error { return nil }); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("waiting for another start: %v, want the start limit", err)
	}
	patient := spec
	patient.StartTimeout = 0
	leaving, leave := context.WithCancel(ctx)
	time.AfterFunc(30*time.Millisecond, leave)
	if err := mgr.WithEndpoint(leaving, patient, func(string) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled while waiting for another start: %v", err)
	}

	inst.mu.Lock()
	inst.starting = false
	inst.cmd, inst.baseURL = &exec.Cmd{}, "http://127.0.0.1:1"
	inst.mu.Unlock()
	func() {
		defer func() { _ = recover() }()
		_ = mgr.WithEndpoint(ctx, spec, func(string) error { panic("fn") })
	}()
	called := false
	if err := mgr.WithEndpoint(ctx, spec, func(string) error { called = true; return nil }); err != nil || !called {
		t.Fatalf("call after a failed start and a panic: called=%v err=%v", called, err)
	}
	inst.mu.Lock()
	inst.idleTimer.Stop()
	inst.cmd = nil
	inst.mu.Unlock()
}
