package localembed

import "strings"

const (
	// LightOnOCR3Preset identifies the single managed local GPU OCR model
	// pinned for selective PDF page OCR.
	LightOnOCR3Preset       = "lightonocr-3-0.8b"
	LightOnOCR3HFRepo       = "prithivMLmods/LightOnOCR-3-0.8B-GGUF"
	LightOnOCR3Model        = "LightOnOCR-3-0.8B.Q4_K_M.gguf"
	LightOnOCR3ModelSHA256  = "290ba9b31716a00dc1cbe1555a2776109f21ae3f4f5c177a2b543c9bc3eab12a"
	LightOnOCR3MMProjFile   = "LightOnOCR-3-0.8B.mmproj-bf16.gguf"
	LightOnOCR3MMProjURL    = "https://huggingface.co/prithivMLmods/LightOnOCR-3-0.8B-GGUF/resolve/main/LightOnOCR-3-0.8B.mmproj-bf16.gguf"
	LightOnOCR3MMProjSHA256 = "23f0d5dba9b7ef73f760e6870826e72d265a8938fdb975ed3b751853f496ac06"
	LightOnOCR3Version      = "lightonocr-3-0.8b-q4km"
)

// DefaultLightOnOCRSpec returns the pinned managed llama-server Spec for
// LightOnOCR-3-0.8B (Q4_K_M + bf16 mmproj) running in vision/chat completions
// mode with thinking/reasoning disabled and 5-minute idle auto-sleep to 0 MB VRAM.
func DefaultLightOnOCRSpec(cacheDir string) Spec {
	return Spec{
		Preset:          LightOnOCR3Preset,
		Model:           LightOnOCR3Model,
		HuggingFaceRepo: LightOnOCR3HFRepo,
		ArtifactFile:    LightOnOCR3Model,
		ExpectedSHA256:  LightOnOCR3ModelSHA256,
		MMProjFilename:  LightOnOCR3MMProjFile,
		MMProjURL:       LightOnOCR3MMProjURL,
		MMProjSHA256:    LightOnOCR3MMProjSHA256,
		ServerMode:      ServerModeChat,
		ContextTokens:   8192, // per slot: a 150 DPI page costs ~2,200 before any output
		ParallelSlots:   4,    // two PDFs at once, two pages each
		IdleTTL:         DefaultIdleTTL,
		CacheDir:        strings.TrimSpace(cacheDir),
		ExtraServerArgs: []string{"--reasoning-format", "none", "--reasoning-budget", "0"},
	}
}
