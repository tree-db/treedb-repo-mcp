package localembed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	DefaultIdleTTL = 5 * time.Minute

	// DefaultMaxEmbeddingContextTokens caps managed llama-server embedding
	// context and physical batch size (-c/-ub/-b) so bidirectional encoders
	// don't blow up laptop RAM with O(ub^2) attention scratch while still
	// providing >1,000 tokens of headroom above default 3000-rune chunks.
	DefaultMaxEmbeddingContextTokens = 4096

	// DefaultMaxChatContextTokens caps the chat/vision context of one request
	// (one llama-server slot when Spec.ParallelSlots is set).
	DefaultMaxChatContextTokens = 8192

	// maxChatParallelSlots bounds Spec.ParallelSlots: every slot reserves its
	// own context memory.
	maxChatParallelSlots = 8

	// ServerModeEmbedding runs llama-server in embedding mode (--embedding --pooling).
	ServerModeEmbedding = "embedding"
	// ServerModeChat runs llama-server in chat/vision completions mode (no --embedding/--pooling).
	ServerModeChat = "chat"
)

// Spec defines a managed local llama-server configuration (embedding or vision/chat).
type Spec struct {
	Preset          string
	Model           string
	HuggingFaceRepo string
	ArtifactFile    string
	ExpectedSHA256  string
	MMProjFilename  string   // optional multimodal projector GGUF filename or absolute path
	MMProjURL       string   // optional explicit download URL for multimodal projector
	MMProjSHA256    string   // optional expected SHA-256 digest for multimodal projector
	ServerMode      string   // "" / "embedding" (default) or "chat"
	ExtraServerArgs []string // optional additional llama-server CLI arguments
	Pooling         string   // "mean" (default) or "last" (embedding mode only)
	ContextTokens   int
	// ParallelSlots (chat mode only) gives the server this many slots, each
	// with its own ContextTokens, and admits at most as many requests at once.
	// Without it llama-server picks several slots that share one ContextTokens
	// cache, so requests running side by side can exhaust each other's context.
	ParallelSlots  int
	Dimensions     int
	SendDimensions bool
	Normalize      bool
	BatchSize      int
	IdleTTL        time.Duration
	// StartTimeout bounds one start including model downloads (0 = no limit).
	// Waiting for a free slot is not part of it.
	StartTimeout time.Duration
	CacheDir     string
	UseGPU       *bool // nil => auto (true on darwin/arm64, false otherwise)
}

func (s Spec) effectiveServerMode() string {
	switch strings.ToLower(strings.TrimSpace(s.ServerMode)) {
	case ServerModeChat:
		return ServerModeChat
	default:
		return ServerModeEmbedding
	}
}

func (s Spec) isChatMode() bool {
	return s.effectiveServerMode() == ServerModeChat
}

func (s Spec) effectivePooling() string {
	switch strings.ToLower(strings.TrimSpace(s.Pooling)) {
	case "last":
		return "last"
	default:
		return "mean"
	}
}

func (s Spec) effectiveContextTokens() int {
	ctxTokens := s.ContextTokens
	if ctxTokens <= 0 {
		ctxTokens = DefaultMaxEmbeddingContextTokens
	}
	maxCtx := DefaultMaxEmbeddingContextTokens
	if s.isChatMode() {
		maxCtx = DefaultMaxChatContextTokens
	}
	if ctxTokens > maxCtx {
		ctxTokens = maxCtx
	}
	return ctxTokens
}

// effectiveParallelSlots returns the explicit slot count, or 0 when the server
// default applies (always for embedding mode).
func (s Spec) effectiveParallelSlots() int {
	if !s.isChatMode() || s.ParallelSlots <= 0 {
		return 0
	}
	return min(s.ParallelSlots, maxChatParallelSlots)
}

func (s Spec) effectiveBatchSize() int {
	if s.BatchSize > 0 {
		return s.BatchSize
	}
	return 16
}

func (s Spec) effectiveUseGPU() bool {
	if s.UseGPU != nil {
		return *s.UseGPU
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		return true
	}
	return runtime.GOOS == "linux" && hasLinuxVulkanGPU()
}

func (s Spec) instanceKey() string {
	artifact := strings.TrimSpace(s.ArtifactFile)
	if artifact == "" {
		artifact = strings.TrimSpace(s.Model)
	}
	base := fmt.Sprintf("%s|%s|%d|%t|%s",
		artifact, s.effectivePooling(), s.effectiveContextTokens(), s.effectiveUseGPU(), strings.TrimSpace(s.CacheDir))
	mode := s.effectiveServerMode()
	mmproj := strings.TrimSpace(s.MMProjFilename)
	if mode == ServerModeEmbedding && mmproj == "" && len(s.ExtraServerArgs) == 0 {
		return base
	}
	return fmt.Sprintf("%s|mode=%s|slots=%d|mmproj=%s|args=%s",
		base, mode, s.effectiveParallelSlots(), mmproj, strings.Join(s.ExtraServerArgs, "\x00"))
}

// InstanceStatus reports the live runtime state of a managed llama-server child.
type InstanceStatus struct {
	Preset     string `json:"preset,omitempty"`
	Model      string `json:"model"`
	ServerMode string `json:"server_mode,omitempty"` // "embedding" or "chat"
	Backend    string `json:"backend"`               // "metal", "vulkan", or "cpu"
	State      string `json:"state"`                 // "running" or "sleeping"
	PID        int    `json:"pid,omitempty"`
	WakeCount  int    `json:"wake_count"`
	IdleTTL    string `json:"idle_ttl,omitempty"`
}

type managedInstance struct {
	key  string
	spec Spec
	// slots admits at most spec.ParallelSlots requests at once (nil = no limit).
	slots chan struct{}

	mu        sync.Mutex
	cmd       *exec.Cmd
	exitCh    <-chan error
	baseURL   string
	pid       int
	inFlight  int
	wakeCount int
	idleTimer *time.Timer
	starting  bool
	startCond *sync.Cond
	lastErr   error
	closed    bool
}

// Manager supervises lazy-started, idle-sleeping llama-server child processes
// shared across all collections and repositories in the current process.
type Manager struct {
	mu         sync.Mutex
	instances  map[string]*managedInstance
	httpClient *http.Client
}

var (
	defaultMgrOnce sync.Once
	defaultMgr     *Manager
)

// DefaultManager returns the process-wide managed llama-server supervisor.
func DefaultManager() *Manager {
	defaultMgrOnce.Do(func() {
		defaultMgr = NewManager()
	})
	return defaultMgr
}

// NewManager creates an isolated managed llama-server supervisor (useful for tests).
func NewManager() *Manager {
	return &Manager{
		instances: make(map[string]*managedInstance),
		httpClient: &http.Client{
			Timeout: 120 * time.Second,
		},
	}
}

func (m *Manager) getOrCreate(spec Spec) *managedInstance {
	key := spec.instanceKey()
	m.mu.Lock()
	defer m.mu.Unlock()
	if inst, ok := m.instances[key]; ok {
		return inst
	}
	inst := &managedInstance{
		key:  key,
		spec: spec,
	}
	if n := spec.effectiveParallelSlots(); n > 0 {
		inst.slots = make(chan struct{}, n)
	}
	inst.startCond = sync.NewCond(&inst.mu)
	m.instances[key] = inst
	return inst
}

// Warmup downloads assets (if needed) and starts the managed llama-server so it
// is ready for immediate queries.
func (m *Manager) Warmup(ctx context.Context, spec Spec) (InstanceStatus, error) {
	inst := m.getOrCreate(spec)
	if _, err := m.ensureAwake(ctx, inst); err != nil {
		return InstanceStatus{}, err
	}
	inst.mu.Lock()
	inst.resetIdleTimerLocked(m)
	st := inst.statusLocked()
	inst.mu.Unlock()
	return st, nil
}

// WithEndpoint lazily starts or wakes the managed llama-server for spec,
// holds an in-flight lease while invoking fn(baseURL), and resets the idle
// auto-sleep timer once fn completes. With Spec.ParallelSlots set it first waits
// for a free slot, so time spent queueing is never part of fn.
func (m *Manager) WithEndpoint(ctx context.Context, spec Spec, fn func(baseURL string) error) error {
	if fn == nil {
		return nil
	}
	inst := m.getOrCreate(spec)
	if inst.slots != nil {
		select {
		case inst.slots <- struct{}{}:
			defer func() { <-inst.slots }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	startCtx, cancel := ctx, context.CancelFunc(func() {})
	if spec.StartTimeout > 0 {
		startCtx, cancel = context.WithTimeout(ctx, spec.StartTimeout)
	}
	baseURL, err := m.acquireForRequest(startCtx, inst)
	cancel()
	if err != nil {
		return err
	}
	defer m.releaseAfterRequest(inst)
	return fn(baseURL)
}

// Embed generates embeddings for texts using the managed llama-server, lazily
// starting or waking it if sleeping and resetting the idle auto-sleep timer.
func (m *Manager) Embed(ctx context.Context, spec Spec, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	inst := m.getOrCreate(spec)
	baseURL, err := m.acquireForRequest(ctx, inst)
	if err != nil {
		return nil, err
	}
	defer m.releaseAfterRequest(inst)

	batchSize := spec.effectiveBatchSize()
	out := make([][]float32, 0, len(texts))
	modelName := strings.TrimSpace(spec.Model)
	if modelName == "" {
		modelName = filepath.Base(spec.ArtifactFile)
	}
	for start := 0; start < len(texts); start += batchSize {
		end := start + batchSize
		if end > len(texts) {
			end = len(texts)
		}
		vecs, err := m.postEmbeddings(ctx, baseURL, modelName, texts[start:end], spec)
		if err != nil {
			return nil, err
		}
		out = append(out, vecs...)
	}
	return out, nil
}

// Status returns a snapshot of all managed embedder instances.
func (m *Manager) Status() []InstanceStatus {
	m.mu.Lock()
	insts := make([]*managedInstance, 0, len(m.instances))
	for _, inst := range m.instances {
		insts = append(insts, inst)
	}
	m.mu.Unlock()

	out := make([]InstanceStatus, 0, len(insts))
	for _, inst := range insts {
		inst.mu.Lock()
		out = append(out, inst.statusLocked())
		inst.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out
}

// Shutdown cleanly terminates all managed llama-server child processes.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	insts := make([]*managedInstance, 0, len(m.instances))
	for _, inst := range m.instances {
		insts = append(insts, inst)
	}
	m.mu.Unlock()

	for _, inst := range insts {
		inst.mu.Lock()
		inst.closed = true
		if inst.idleTimer != nil {
			inst.idleTimer.Stop()
			inst.idleTimer = nil
		}
		cmd := inst.cmd
		exitCh := inst.exitCh
		inst.cmd = nil
		inst.exitCh = nil
		inst.baseURL = ""
		inst.pid = 0
		inst.mu.Unlock()
		terminateCmd(cmd, exitCh)
	}
}

func (inst *managedInstance) statusLocked() InstanceStatus {
	backend := "cpu"
	if inst.spec.effectiveUseGPU() {
		switch runtime.GOOS {
		case "darwin":
			backend = "metal"
		case "linux":
			backend = "vulkan"
		default:
			backend = "gpu"
		}
	}
	state := "sleeping"
	if inst.cmd != nil && inst.baseURL != "" {
		state = "running"
	}
	ttlStr := ""
	if inst.spec.IdleTTL > 0 {
		ttlStr = inst.spec.IdleTTL.String()
	}
	return InstanceStatus{
		Preset:     inst.spec.Preset,
		Model:      inst.spec.Model,
		ServerMode: inst.spec.effectiveServerMode(),
		Backend:    backend,
		State:      state,
		PID:        inst.pid,
		WakeCount:  inst.wakeCount,
		IdleTTL:    ttlStr,
	}
}

func (m *Manager) acquireForRequest(ctx context.Context, inst *managedInstance) (string, error) {
	url, err := m.ensureAwake(ctx, inst)
	if err != nil {
		return "", err
	}
	inst.mu.Lock()
	if inst.idleTimer != nil {
		inst.idleTimer.Stop()
		inst.idleTimer = nil
	}
	inst.inFlight++
	inst.mu.Unlock()
	return url, nil
}

func (m *Manager) releaseAfterRequest(inst *managedInstance) {
	inst.mu.Lock()
	if inst.inFlight > 0 {
		inst.inFlight--
	}
	if inst.inFlight == 0 && !inst.closed {
		inst.resetIdleTimerLocked(m)
	}
	inst.mu.Unlock()
}

func (inst *managedInstance) resetIdleTimerLocked(m *Manager) {
	if inst.idleTimer != nil {
		inst.idleTimer.Stop()
		inst.idleTimer = nil
	}
	ttl := inst.spec.IdleTTL
	if ttl <= 0 || inst.closed || inst.cmd == nil {
		return
	}
	inst.idleTimer = time.AfterFunc(ttl, func() {
		inst.mu.Lock()
		if inst.inFlight > 0 || inst.closed || inst.cmd == nil {
			inst.mu.Unlock()
			return
		}
		cmd := inst.cmd
		exitCh := inst.exitCh
		inst.cmd = nil
		inst.exitCh = nil
		inst.baseURL = ""
		inst.pid = 0
		inst.idleTimer = nil
		inst.mu.Unlock()
		terminateCmd(cmd, exitCh)
	})
}

func (m *Manager) ensureAwake(ctx context.Context, inst *managedInstance) (string, error) {
	// Callers that wait for another caller's start wake up when ctx ends.
	stop := context.AfterFunc(ctx, func() {
		inst.mu.Lock()
		inst.startCond.Broadcast()
		inst.mu.Unlock()
	})
	defer stop()
	inst.mu.Lock()
	for {
		if err := ctx.Err(); err != nil {
			inst.mu.Unlock()
			return "", err
		}
		if inst.closed {
			inst.mu.Unlock()
			return "", errors.New("localembed: manager is shut down")
		}
		if inst.cmd != nil && inst.baseURL != "" {
			exited := false
			if inst.exitCh != nil {
				select {
				case <-inst.exitCh:
					exited = true
				default:
				}
			}
			if !exited {
				url := inst.baseURL
				inst.mu.Unlock()
				return url, nil
			}
			// Child exited unexpectedly; clear and restart.
			inst.cmd = nil
			inst.exitCh = nil
			inst.baseURL = ""
			inst.pid = 0
		}
		if inst.starting {
			inst.startCond.Wait()
			continue
		}
		inst.starting = true
		inst.lastErr = nil
		inst.mu.Unlock()

		cmd, exitCh, baseURL, pid, err := m.startChild(ctx, inst.spec)

		inst.mu.Lock()
		inst.starting = false
		if err != nil {
			inst.lastErr = err
			inst.startCond.Broadcast()
			inst.mu.Unlock()
			return "", err
		}
		if inst.closed {
			inst.startCond.Broadcast()
			inst.mu.Unlock()
			terminateCmd(cmd, exitCh)
			return "", errors.New("localembed: manager shut down during startup")
		}
		inst.cmd = cmd
		inst.exitCh = exitCh
		inst.baseURL = baseURL
		inst.pid = pid
		inst.wakeCount++
		inst.startCond.Broadcast()
		inst.mu.Unlock()
		return baseURL, nil
	}
}

func buildLlamaServerArgs(modelPath, mmprojPath string, port int, spec Spec) []string {
	ctxTokens := spec.effectiveContextTokens()
	if spec.isChatMode() {
		args := []string{"-m", modelPath}
		if strings.TrimSpace(mmprojPath) != "" {
			args = append(args, "--mmproj", mmprojPath)
		}
		if slots := spec.effectiveParallelSlots(); slots > 0 {
			args = append(args,
				"-c", strconv.Itoa(ctxTokens*slots),
				"--parallel", strconv.Itoa(slots),
				"--no-kv-unified",
			)
		} else {
			args = append(args, "-c", strconv.Itoa(ctxTokens))
		}
		args = append(args,
			"--host", "127.0.0.1",
			"--port", strconv.Itoa(port),
		)
		if spec.effectiveUseGPU() {
			args = append(args, "-ngl", "99", "-fa", "on")
		} else {
			threads := runtime.NumCPU()
			if threads < 1 {
				threads = 4
			}
			args = append(args, "-t", strconv.Itoa(threads))
		}
		if len(spec.ExtraServerArgs) > 0 {
			args = append(args, spec.ExtraServerArgs...)
		}
		return args
	}

	ctxStr := strconv.Itoa(ctxTokens)
	args := []string{
		"-m", modelPath,
		"--embedding",
		"--pooling", spec.effectivePooling(),
		"-c", ctxStr,
		"-ub", ctxStr,
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(port),
	}
	if strings.TrimSpace(mmprojPath) != "" {
		args = append(args, "--mmproj", mmprojPath)
	}
	if spec.effectiveUseGPU() {
		args = append(args, "-ngl", "99", "-fa", "on", "-b", ctxStr)
	} else {
		threads := runtime.NumCPU()
		if threads < 1 {
			threads = 4
		}
		args = append(args, "-t", strconv.Itoa(threads), "-b", ctxStr)
	}
	if len(spec.ExtraServerArgs) > 0 {
		args = append(args, spec.ExtraServerArgs...)
	}
	return args
}

func (m *Manager) startChild(ctx context.Context, spec Spec) (*exec.Cmd, <-chan error, string, int, error) {
	llamaBin, err := EnsureLlamaServer(ctx, spec.CacheDir)
	if err != nil {
		return nil, nil, "", 0, err
	}
	artifact := strings.TrimSpace(spec.ArtifactFile)
	if artifact == "" {
		artifact = strings.TrimSpace(spec.Model)
	}
	modelPath, err := EnsureModel(ctx, spec.CacheDir, spec.HuggingFaceRepo, artifact, spec.ExpectedSHA256)
	if err != nil {
		return nil, nil, "", 0, err
	}
	mmprojPath := ""
	if strings.TrimSpace(spec.MMProjFilename) != "" {
		mmprojPath, err = EnsureArtifact(ctx, spec.CacheDir, spec.HuggingFaceRepo, spec.MMProjFilename, spec.MMProjURL, spec.MMProjSHA256)
		if err != nil {
			return nil, nil, "", 0, err
		}
	}

	port, err := reserveLoopbackPort()
	if err != nil {
		return nil, nil, "", 0, fmt.Errorf("localembed: reserve port: %w", err)
	}

	args := buildLlamaServerArgs(modelPath, mmprojPath, port, spec)

	cmd := exec.Command(llamaBin, args...)
	env := os.Environ()
	binDir := filepath.Dir(llamaBin)
	if runtime.GOOS == "darwin" {
		env = appendEnvPath(env, "DYLD_LIBRARY_PATH", binDir)
	} else {
		env = appendEnvPath(env, "LD_LIBRARY_PATH", binDir)
	}
	cmd.Env = env

	var logBuf limitedTailBuffer
	logBuf.max = 4096
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf

	if err := cmd.Start(); err != nil {
		return nil, nil, "", 0, fmt.Errorf("localembed: start %s: %w", llamaBin, err)
	}
	exitCh := make(chan error, 1)
	go func() {
		exitCh <- cmd.Wait()
		close(exitCh)
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	healthURL := baseURL + "/health"
	healthClient := &http.Client{Timeout: 1 * time.Second}
	deadline := time.Now().Add(60 * time.Second)

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			terminateCmd(cmd, exitCh)
			return nil, nil, "", 0, ctx.Err()
		case waitErr := <-exitCh:
			return nil, nil, "", 0, fmt.Errorf("localembed: llama-server exited during startup (%v): %s", waitErr, strings.TrimSpace(logBuf.String()))
		default:
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
		resp, err := healthClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return cmd, exitCh, baseURL, cmd.Process.Pid, nil
			}
		}
		time.Sleep(50 * time.Millisecond)
	}

	terminateCmd(cmd, exitCh)
	return nil, nil, "", 0, fmt.Errorf("localembed: timed out waiting for llama-server /health: %s", strings.TrimSpace(logBuf.String()))
}

func (m *Manager) postEmbeddings(ctx context.Context, baseURL, modelName string, inputs []string, spec Spec) ([][]float32, error) {
	payload := map[string]any{
		"model": modelName,
		"input": inputs,
	}
	if spec.SendDimensions && spec.Dimensions > 0 {
		payload["dimensions"] = spec.Dimensions
	}
	rawBody, err := jsoncodec.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/embeddings", bytes.NewReader(rawBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("localembed: POST /v1/embeddings: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("localembed: HTTP %d from /v1/embeddings: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}
	respRaw, err := jsoncodec.ReadAllAndTrim(resp.Body, 0)
	if err != nil {
		return nil, fmt.Errorf("localembed: read /v1/embeddings: %w", err)
	}
	type embedRow struct {
		Index     int
		Embedding []float32
	}
	var rows []embedRow
	if err := jsoncodec.DecodeObjectStrict(respRaw, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) != "data" {
			return nil
		}
		if dt == jsonparser.Null {
			return nil
		}
		if dt != jsonparser.Array {
			return fmt.Errorf("expected data array, got %s", dt)
		}
		return jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
			if elemType != jsonparser.Object {
				return fmt.Errorf("expected embedding row object, got %s", elemType)
			}
			var r embedRow
			if err := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
				var fErr error
				switch string(k) {
				case "index":
					r.Index, fErr = jsoncodec.Int(v, vdt)
				case "embedding":
					r.Embedding, fErr = jsoncodec.Float32Slice(v, vdt)
				}
				return fErr
			}); err != nil {
				return err
			}
			rows = append(rows, r)
			return nil
		})
	}); err != nil {
		return nil, fmt.Errorf("localembed: decode /v1/embeddings: %w", err)
	}
	if len(rows) != len(inputs) {
		return nil, fmt.Errorf("localembed: got %d embeddings for %d inputs", len(rows), len(inputs))
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Index < rows[j].Index })
	out := make([][]float32, len(rows))
	for i, row := range rows {
		vec := row.Embedding
		if spec.Dimensions > 0 && len(vec) > spec.Dimensions {
			vec = vec[:spec.Dimensions]
		}
		if spec.Dimensions > 0 && len(vec) != spec.Dimensions {
			return nil, fmt.Errorf("localembed: embedding[%d] dim=%d want %d", i, len(vec), spec.Dimensions)
		}
		if spec.Normalize {
			normalizeFloat32(vec)
		}
		out[i] = vec
	}
	return out, nil
}

func normalizeFloat32(v []float32) {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return
	}
	inv := float32(1.0 / math.Sqrt(sum))
	for i := range v {
		v[i] *= inv
	}
}

func reserveLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return 0, errors.New("unexpected listener address type")
	}
	return addr.Port, nil
}

func terminateCmd(cmd *exec.Cmd, exitCh <-chan error) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	if exitCh == nil {
		return
	}
	select {
	case <-exitCh:
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		<-exitCh
	}
}

func appendEnvPath(env []string, key, dir string) []string {
	prefix := key + "="
	for i, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			cur := strings.TrimPrefix(entry, prefix)
			if cur == "" {
				env[i] = prefix + dir
			} else {
				env[i] = prefix + dir + string(os.PathListSeparator) + cur
			}
			return env
		}
	}
	return append(env, prefix+dir)
}

type limitedTailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (b *limitedTailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if b.max > 0 && len(b.buf) > b.max {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-b.max:]...)
	}
	return len(p), nil
}

func (b *limitedTailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
