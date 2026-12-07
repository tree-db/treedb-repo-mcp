package localembed

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// writeFakeLlamaServer creates a tiny executable Python script that mimics
// llama-server's --port, /health, and /v1/embeddings endpoints.
func writeFakeLlamaServer(t *testing.T, dir string) string {
	t.Helper()
	script := `#!/usr/bin/env python3
import http.server, json, signal, sys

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
        if self.path == "/v1/embeddings":
            n = int(self.headers.get("Content-Length", "0"))
            body = json.loads(self.rfile.read(n).decode("utf-8"))
            inputs = body.get("input", [])
            if isinstance(inputs, str):
                inputs = [inputs]
            data = []
            for idx, txt in enumerate(inputs):
                base = float(len(txt) % 7 + 1)
                data.append({"index": idx, "embedding": [base, 2.0, 3.0, 4.0, 5.0, 6.0]})
            out = json.dumps({"data": data}).encode("utf-8")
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
	binPath := filepath.Join(dir, "fake-llama-server")
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake-llama-server: %v", err)
	}
	return binPath
}

func TestManagerLazyStartSingleflightMatryoshkaAndIdleSleep(t *testing.T) {
	tmp := t.TempDir()
	fakeBin := writeFakeLlamaServer(t, tmp)
	modelPath := filepath.Join(tmp, "dummy.gguf")
	if err := os.WriteFile(modelPath, []byte("gguf-placeholder"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TREEDB_LLAMA_SERVER_BIN", fakeBin)

	mgr := NewManager()
	defer mgr.Shutdown()

	useGPU := false
	spec := Spec{
		Preset:        "test-preset",
		Model:         "dummy.gguf",
		ArtifactFile:  modelPath,
		Pooling:       "mean",
		ContextTokens: 2048,
		Dimensions:    4, // Matryoshka truncate from 6 -> 4
		Normalize:     true,
		BatchSize:     2,
		IdleTTL:       250 * time.Millisecond,
		CacheDir:      tmp,
		UseGPU:        &useGPU,
	}

	// 1. Lazy start: no instances running yet.
	if st := mgr.Status(); len(st) != 0 {
		t.Fatalf("expected 0 instances before first Embed, got %+v", st)
	}

	// 2. Concurrent singleflight Embed calls spawn only ONE child process.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			vecs, err := mgr.Embed(context.Background(), spec, []string{"alpha", "beta", "gamma"})
			if err != nil {
				errs <- err
				return
			}
			if len(vecs) != 3 {
				errs <- os.ErrInvalid
				return
			}
			for _, v := range vecs {
				if len(v) != 4 {
					errs <- os.ErrInvalid
					return
				}
				var normSq float64
				for _, x := range v {
					normSq += float64(x) * float64(x)
				}
				if math.Abs(normSq-1.0) > 1e-4 {
					errs <- os.ErrInvalid
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Embed failed: %v", err)
	}

	st := mgr.Status()
	if len(st) != 1 || st[0].State != "running" || st[0].WakeCount != 1 {
		t.Fatalf("expected 1 running instance with WakeCount=1, got %+v", st)
	}

	// 3. Idle auto-sleep: wait past IdleTTL and verify server went to sleep.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st = mgr.Status()
		if len(st) == 1 && st[0].State == "sleeping" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(st) != 1 || st[0].State != "sleeping" {
		t.Fatalf("expected instance to auto-sleep after idle TTL, got %+v", st)
	}

	// 4. Transparent wake on next Embed().
	vecs, err := mgr.Embed(context.Background(), spec, []string{"wake up"})
	if err != nil {
		t.Fatalf("Embed after sleep: %v", err)
	}
	if len(vecs) != 1 || len(vecs[0]) != 4 {
		t.Fatalf("unexpected wake embeddings: %+v", vecs)
	}
	st = mgr.Status()
	if len(st) != 1 || st[0].State != "running" || st[0].WakeCount != 2 {
		t.Fatalf("expected WakeCount=2 after transparent wake, got %+v", st)
	}

	// 5. Clean Shutdown.
	mgr.Shutdown()
	st = mgr.Status()
	if len(st) != 1 || st[0].State != "sleeping" || st[0].PID != 0 {
		t.Fatalf("expected sleeping/PID=0 after Shutdown, got %+v", st)
	}
}

func TestExtractTarGzRejectsPathTraversal(t *testing.T) {
	tmp := t.TempDir()
	tarPath := filepath.Join(tmp, "evil.tar.gz")
	f, err := os.Create(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name: "top/../../escape.txt",
		Mode: 0o644,
		Size: 4,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("evil")); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()
	_ = f.Close()

	dst := filepath.Join(tmp, "out")
	if err := extractTarGzStripTop(tarPath, dst); err == nil {
		t.Fatalf("expected path traversal error from extractTarGzStripTop")
	}
}

func TestBuildLlamaServerArgs_EmbeddingUBatchMatchesEffectiveContext(t *testing.T) {
	assertPair := func(t *testing.T, args []string, flag, want string) {
		t.Helper()
		for i := 0; i < len(args)-1; i++ {
			if args[i] == flag {
				if args[i+1] != want {
					t.Fatalf("flag %s = %q, want %q (args=%v)", flag, args[i+1], want, args)
				}
				return
			}
		}
		t.Fatalf("missing flag %s in args=%v", flag, args)
	}

	boolPtr := func(v bool) *bool { return &v }

	cases := []struct {
		name      string
		spec      Spec
		wantCtx   int
		wantStr   string
		checkUB   bool
	}{
		{
			name: "embeddinggemma-2_8k_gpu_clamped_to_4096",
			spec: Spec{
				Model:         "embeddinggemma-2-UD-Q4_K_XL.gguf",
				Pooling:       "mean",
				ContextTokens: 8192,
				UseGPU:        boolPtr(true),
			},
			wantCtx: 4096,
			wantStr: "4096",
			checkUB: true,
		},
		{
			name: "embeddinggemma-2_8k_cpu_clamped_to_4096",
			spec: Spec{
				Model:         "embeddinggemma-2-UD-Q4_K_XL.gguf",
				Pooling:       "mean",
				ContextTokens: 8192,
				UseGPU:        boolPtr(false),
			},
			wantCtx: 4096,
			wantStr: "4096",
			checkUB: true,
		},
		{
			name: "qwen3_32k_clamped_to_4096",
			spec: Spec{
				Model:         "Qwen3-Embedding-0.6B-Q8_0.gguf",
				Pooling:       "last",
				ContextTokens: 32768,
				UseGPU:        boolPtr(true),
			},
			wantCtx: 4096,
			wantStr: "4096",
			checkUB: true,
		},
		{
			name: "explicit_smaller_2048_preserved",
			spec: Spec{
				Model:         "small.gguf",
				Pooling:       "mean",
				ContextTokens: 2048,
				UseGPU:        boolPtr(false),
			},
			wantCtx: 2048,
			wantStr: "2048",
			checkUB: true,
		},
		{
			name: "chat_mode_keeps_8192",
			spec: Spec{
				Model:         "vision.gguf",
				ServerMode:    ServerModeChat,
				ContextTokens: 8192,
				UseGPU:        boolPtr(true),
			},
			wantCtx: 8192,
			wantStr: "8192",
			checkUB: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.spec.effectiveContextTokens(); got != tc.wantCtx {
				t.Fatalf("effectiveContextTokens() = %d, want %d", got, tc.wantCtx)
			}
			args := buildLlamaServerArgs("/models/m.gguf", "", 18080, tc.spec)
			assertPair(t, args, "-c", tc.wantStr)
			if tc.checkUB {
				assertPair(t, args, "-ub", tc.wantStr)
				assertPair(t, args, "-b", tc.wantStr)
				emb := &managedEmbedder{spec: tc.spec}
				if got := emb.MaxContextTokens(); got != tc.wantCtx {
					t.Fatalf("MaxContextTokens() = %d, want %d", got, tc.wantCtx)
				}
			}
		})
	}
}
