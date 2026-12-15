package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

const (
	defaultTraceTailBrainDir     = "~/.gemini/antigravity-cli/brain"
	defaultTraceTailCursorFile   = "~/.local/share/treedb-repo-mcp/trace-tail-cursors.json"
	defaultTraceTailPiCursorFile = "~/.local/share/treedb-repo-mcp/trace-tail-pi-cursors.json"
)

func runTraceTail(args []string) error {
	ctx, cancel := signalContext()
	defer cancel()
	return runTraceTailWithContext(ctx, args)
}

func runTraceTailWithContext(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("trace-tail", flag.ContinueOnError)
	defaultEndpoint := "http://127.0.0.1:7337"
	if envURL := strings.TrimSpace(os.Getenv("TREEDB_MCP_URL")); envURL != "" {
		defaultEndpoint = strings.TrimSuffix(strings.TrimRight(envURL, "/"), "/mcp")
	}

	brainDir := fs.String("brain-dir", defaultTraceTailBrainDir, "Path to AGY brain directory containing <conv-id>/.system_generated/logs/transcript.jsonl (empty disables AGY tailer)")
	enablePi := fs.Bool("pi", false, "Opt in to Pi v3 session JSONL tailing using the default sessions directory (~/.pi/agent/sessions) unless --pi-sessions-dir is set")
	piSessionsDir := fs.String("pi-sessions-dir", "", "Path to Pi v3 sessions directory containing recursive *.jsonl session logs (opt-in; empty disables unless --pi is set)")
	endpoint := fs.String("endpoint", defaultEndpoint, "TreeDB HTTP base URL (ships OTLP JSON to <endpoint>/v1/traces and presence to <endpoint>/api/agents/heartbeat)")
	cursorFile := fs.String("cursor-file", defaultTraceTailCursorFile, "Path to persisted AGY incremental byte-offset/inode cursor JSON file")
	piCursorFile := fs.String("pi-cursor-file", defaultTraceTailPiCursorFile, "Path to persisted Pi incremental byte-offset/inode cursor JSON file (defaults to <cursor-file>.pi.json when --cursor-file is customized)")
	pollInterval := fs.Duration("poll-interval", 2*time.Second, "Polling interval when running continuously")
	once := fs.Bool("once", false, "Run a single incremental scan pass and exit cleanly")

	if err := fs.Parse(args); err != nil {
		return err
	}

	var cursorFlagSet, piCursorFlagSet bool
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "cursor-file":
			cursorFlagSet = true
		case "pi-cursor-file":
			piCursorFlagSet = true
		}
	})

	resolvedBrain := config.ExpandHomePath(strings.TrimSpace(*brainDir))
	resolvedPiSessions := config.ExpandHomePath(strings.TrimSpace(*piSessionsDir))
	if resolvedPiSessions == "" && *enablePi {
		resolvedPiSessions = config.ExpandHomePath(traces.DefaultPiSessionsDir())
	}
	if resolvedBrain == "" && resolvedPiSessions == "" {
		return errors.New("trace-tail: at least one of --brain-dir, --pi, or --pi-sessions-dir must be enabled")
	}

	resolvedCursor := config.ExpandHomePath(strings.TrimSpace(*cursorFile))
	var resolvedPiCursor string
	if resolvedPiSessions != "" {
		switch {
		case piCursorFlagSet:
			resolvedPiCursor = config.ExpandHomePath(strings.TrimSpace(*piCursorFile))
		case cursorFlagSet && resolvedCursor != "":
			resolvedPiCursor = resolvedCursor + ".pi.json"
		default:
			resolvedPiCursor = config.ExpandHomePath(defaultTraceTailPiCursorFile)
		}
	}

	if resolvedBrain != "" && resolvedPiSessions != "" && resolvedCursor != "" && resolvedPiCursor != "" &&
		canonicalCursorPath(resolvedCursor) == canonicalCursorPath(resolvedPiCursor) {
		return errors.New("trace-tail: --cursor-file and --pi-cursor-file must be distinct paths")
	}

	ep := strings.TrimSpace(*endpoint)

	var agyTailer *traces.AGYTailer
	if resolvedBrain != "" {
		if resolvedCursor != "" {
			if err := os.MkdirAll(filepath.Dir(resolvedCursor), 0o755); err != nil {
				return fmt.Errorf("create cursor dir: %w", err)
			}
		}
		var err error
		agyTailer, err = traces.NewAGYTailer(traces.AGYTailerOptions{
			BrainDir:   resolvedBrain,
			Endpoint:   ep,
			CursorFile: resolvedCursor,
			Logf:       log.Printf,
		})
		if err != nil {
			return err
		}
	}

	var piTailer *traces.PiTailer
	if resolvedPiSessions != "" {
		if resolvedPiCursor != "" {
			if err := os.MkdirAll(filepath.Dir(resolvedPiCursor), 0o755); err != nil {
				return fmt.Errorf("create pi cursor dir: %w", err)
			}
		}
		var err error
		piTailer, err = traces.NewPiTailer(traces.PiTailerOptions{
			SessionsDir: resolvedPiSessions,
			Endpoint:    ep,
			CursorFile:  resolvedPiCursor,
			Logf:        log.Printf,
		})
		if err != nil {
			return err
		}
	}

	if *once {
		var total traces.TailerScanStats
		var errs []error
		if agyTailer != nil {
			stats, err := agyTailer.ScanOnce(ctx)
			total.FilesScanned += stats.FilesScanned
			total.LinesRead += stats.LinesRead
			total.BytesRead += stats.BytesRead
			total.SpansShipped += stats.SpansShipped
			total.PresenceSent += stats.PresenceSent
			if err != nil {
				errs = append(errs, err)
			}
		}
		if piTailer != nil {
			stats, err := piTailer.ScanOnce(ctx)
			total.FilesScanned += stats.FilesScanned
			total.LinesRead += stats.LinesRead
			total.BytesRead += stats.BytesRead
			total.SpansShipped += stats.SpansShipped
			total.PresenceSent += stats.PresenceSent
			if err != nil {
				errs = append(errs, err)
			}
		}
		if err := errors.Join(errs...); err != nil {
			return err
		}
		fmt.Printf("trace-tail: files=%d lines=%d bytes=%d spans=%d heartbeats=%d\n",
			total.FilesScanned, total.LinesRead, total.BytesRead, total.SpansShipped, total.PresenceSent)
		return nil
	}

	log.Printf("trace-tail: watching agy=%q (cursors=%q) pi=%q (cursors=%q) -> %s (poll=%s)",
		resolvedBrain, resolvedCursor, resolvedPiSessions, resolvedPiCursor, ep, *pollInterval)

	if agyTailer != nil && piTailer != nil {
		var wg sync.WaitGroup
		var errMu sync.Mutex
		var errs []error
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := agyTailer.Run(ctx, *pollInterval); err != nil {
				errMu.Lock()
				errs = append(errs, err)
				errMu.Unlock()
			}
		}()
		go func() {
			defer wg.Done()
			if err := piTailer.Run(ctx, *pollInterval); err != nil {
				errMu.Lock()
				errs = append(errs, err)
				errMu.Unlock()
			}
		}()
		wg.Wait()
		return errors.Join(errs...)
	}
	if agyTailer != nil {
		return agyTailer.Run(ctx, *pollInterval)
	}
	return piTailer.Run(ctx, *pollInterval)
}

func canonicalCursorPath(p string) string {
	canon := config.CanonicalPath(p)
	if canon == "" {
		return ""
	}
	cur := canon
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return canon
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}
