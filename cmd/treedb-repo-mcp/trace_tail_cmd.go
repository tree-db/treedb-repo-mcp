package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func runTraceTail(args []string) error {
	fs := flag.NewFlagSet("trace-tail", flag.ContinueOnError)
	defaultBrain := "~/.gemini/antigravity-cli/brain"
	defaultCursor := "~/.local/share/treedb-repo-mcp/trace-tail-cursors.json"
	defaultEndpoint := "http://127.0.0.1:7337"
	if envURL := strings.TrimSpace(os.Getenv("TREEDB_MCP_URL")); envURL != "" {
		defaultEndpoint = strings.TrimSuffix(strings.TrimRight(envURL, "/"), "/mcp")
	}

	brainDir := fs.String("brain-dir", defaultBrain, "Path to AGY brain directory containing <conv-id>/.system_generated/logs/transcript.jsonl")
	endpoint := fs.String("endpoint", defaultEndpoint, "TreeDB HTTP base URL (ships OTLP JSON to <endpoint>/v1/traces and presence to <endpoint>/api/agents/heartbeat)")
	cursorFile := fs.String("cursor-file", defaultCursor, "Path to persisted incremental byte-offset/inode cursor JSON file")
	pollInterval := fs.Duration("poll-interval", 2*time.Second, "Polling interval when running continuously")
	once := fs.Bool("once", false, "Run a single incremental scan pass and exit cleanly")

	if err := fs.Parse(args); err != nil {
		return err
	}

	resolvedBrain := config.ExpandHomePath(strings.TrimSpace(*brainDir))
	resolvedCursor := config.ExpandHomePath(strings.TrimSpace(*cursorFile))
	if resolvedCursor != "" {
		if err := os.MkdirAll(filepath.Dir(resolvedCursor), 0o755); err != nil {
			return fmt.Errorf("create cursor dir: %w", err)
		}
	}

	tailer, err := traces.NewAGYTailer(traces.AGYTailerOptions{
		BrainDir:   resolvedBrain,
		Endpoint:   strings.TrimSpace(*endpoint),
		CursorFile: resolvedCursor,
		Logf:       log.Printf,
	})
	if err != nil {
		return err
	}

	ctx, cancel := signalContext()
	defer cancel()

	if *once {
		stats, err := tailer.ScanOnce(ctx)
		if err != nil {
			return err
		}
		fmt.Printf("trace-tail: files=%d lines=%d bytes=%d spans=%d heartbeats=%d\n",
			stats.FilesScanned, stats.LinesRead, stats.BytesRead, stats.SpansShipped, stats.PresenceSent)
		return nil
	}

	log.Printf("trace-tail: watching %s -> %s (poll=%s, cursors=%s)", resolvedBrain, strings.TrimSpace(*endpoint), *pollInterval, resolvedCursor)
	return tailer.Run(ctx, *pollInterval)
}
