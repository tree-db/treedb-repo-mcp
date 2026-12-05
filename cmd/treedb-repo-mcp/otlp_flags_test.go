package main

import (
	"flag"
	"testing"
	"time"
)

func TestOTLPFlagsAndEnvPrecedence(t *testing.T) {
	// 1. Default off
	t.Setenv("TREEDB_OTLP_HTTP", "")
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	if err := fs.Parse(nil); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cf.otlpHTTP {
		t.Fatalf("expected otlpHTTP default false")
	}
	if cf.otlpQueueSize != 4096 {
		t.Fatalf("otlpQueueSize = %d, want 4096", cf.otlpQueueSize)
	}
	rawTTL, err := parseDurationWithDays(cf.tracesRawTTL)
	if err != nil || rawTTL != 14*24*time.Hour {
		t.Fatalf("tracesRawTTL = (%v, %v), want 14d", rawTTL, err)
	}
	metaTTL, err := parseDurationWithDays(cf.tracesMetaTTL)
	if err != nil || metaTTL != 90*24*time.Hour {
		t.Fatalf("tracesMetaTTL = (%v, %v), want 90d", metaTTL, err)
	}

	// 2. TREEDB_OTLP_HTTP=1 enables by default, CLI --otlp-http=false overrides env
	t.Setenv("TREEDB_OTLP_HTTP", "1")
	fs2 := flag.NewFlagSet("test2", flag.ContinueOnError)
	var cf2 commonFlags
	bindCommonFlags(fs2, &cf2)
	if err := fs2.Parse(nil); err != nil {
		t.Fatalf("parse2: %v", err)
	}
	if !cf2.otlpHTTP {
		t.Fatalf("expected TREEDB_OTLP_HTTP=1 to enable otlpHTTP")
	}

	fs3 := flag.NewFlagSet("test3", flag.ContinueOnError)
	var cf3 commonFlags
	bindCommonFlags(fs3, &cf3)
	if err := fs3.Parse([]string{"--otlp-http=false", "--otlp-queue-size=2048", "--traces-raw-ttl=7d", "--traces-meta-ttl=30d"}); err != nil {
		t.Fatalf("parse3: %v", err)
	}
	if cf3.otlpHTTP {
		t.Fatalf("expected --otlp-http=false to override TREEDB_OTLP_HTTP=1")
	}
	if cf3.otlpQueueSize != 2048 {
		t.Fatalf("otlpQueueSize = %d, want 2048", cf3.otlpQueueSize)
	}
	if d, err := parseDurationWithDays(cf3.tracesRawTTL); err != nil || d != 7*24*time.Hour {
		t.Fatalf("tracesRawTTL = (%v, %v), want 7d", d, err)
	}
	if d, err := parseDurationWithDays(cf3.tracesMetaTTL); err != nil || d != 30*24*time.Hour {
		t.Fatalf("tracesMetaTTL = (%v, %v), want 30d", d, err)
	}
}
