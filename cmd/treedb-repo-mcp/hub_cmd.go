package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/hub"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

func runHub(args []string) error {
	ctx, cancel := signalContext()
	defer cancel()
	return runHubWithWriters(ctx, args, os.Stdout, os.Stderr)
}

func runHubWithWriters(_ context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		hubUsage(stderr)
		return fmt.Errorf("hub: missing subcommand (want validate or build)")
	}
	sub := args[0]
	subArgs := args[1:]
	switch sub {
	case "validate":
		return runHubValidate(subArgs, stdout, stderr)
	case "build":
		return runHubBuild(subArgs, stdout, stderr)
	case "-h", "--help", "help":
		hubUsage(stdout)
		return nil
	default:
		hubUsage(stderr)
		return fmt.Errorf("hub: unknown subcommand %q (want validate or build)", sub)
	}
}

func hubUsage(w io.Writer) {
	fmt.Fprint(w, `Usage:
  treedb-repo-mcp hub <subcommand> [flags]

Subcommands:
  validate  Validate static hub registry entries under --dir
  build     Validate and build static catalog site (v1/registry.json, v1/packages.json, llms.txt, index.html)
`)
}

type hubValidateOutput struct {
	Dir     string `json:"dir"`
	Entries int    `json:"entries"`
	Valid   bool   `json:"valid"`
}

func runHubValidate(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("hub validate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", filepath.Join("hub", "registry", "v1", "repos"), "Directory containing v1 registry entry JSON files")
	asJSON := fs.Bool("json", false, "Emit structured JSON output")

	posArgs, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(posArgs) > 0 {
		return fmt.Errorf("hub validate does not accept positional arguments: %s", strings.Join(posArgs, " "))
	}

	entries, err := hub.LoadRegistryDir(strings.TrimSpace(*dir))
	if err != nil {
		return err
	}

	if *asJSON {
		enc := jsoncodec.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(hubValidateOutput{
			Dir:     strings.TrimSpace(*dir),
			Entries: len(entries),
			Valid:   true,
		})
	}
	fmt.Fprintf(stdout, "hub validate: OK (%d valid entries in %s)\n", len(entries), strings.TrimSpace(*dir))
	return nil
}

type hubBuildOutput struct {
	Dir     string   `json:"dir"`
	OutDir  string   `json:"out_dir"`
	Entries int      `json:"entries"`
	Files   []string `json:"files"`
}

func runHubBuild(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("hub build", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", filepath.Join("hub", "registry", "v1", "repos"), "Directory containing v1 registry entry JSON files")
	outDir := fs.String("out", "_hub_site", "Output directory for generated static catalog site")
	asJSON := fs.Bool("json", false, "Emit structured JSON output")

	posArgs, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(posArgs) > 0 {
		return fmt.Errorf("hub build does not accept positional arguments: %s", strings.Join(posArgs, " "))
	}

	inDir := strings.TrimSpace(*dir)
	targetOut := strings.TrimSpace(*outDir)
	cat, err := hub.BuildStaticSite(inDir, targetOut)
	if err != nil {
		return err
	}

	emitted := []string{
		filepath.Join(targetOut, "v1", "registry.json"),
		filepath.Join(targetOut, "v1", "packages.json"),
		filepath.Join(targetOut, "llms.txt"),
		filepath.Join(targetOut, "index.html"),
	}

	if *asJSON {
		enc := jsoncodec.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(hubBuildOutput{
			Dir:     inDir,
			OutDir:  targetOut,
			Entries: len(cat.Entries),
			Files:   emitted,
		})
	}
	fmt.Fprintf(stdout, "hub build: wrote %d entries to %s\n", len(cat.Entries), targetOut)
	return nil
}
