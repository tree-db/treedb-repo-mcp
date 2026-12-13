package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/crypto"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

func runKeyCommand(args []string) error {
	return runKeyCommandTo(os.Stdout, args)
}

func runKeyCommandTo(w io.Writer, args []string) error {
	if len(args) == 0 {
		return keyUsageError()
	}
	sub := strings.TrimSpace(args[0])
	rest := args[1:]
	switch sub {
	case "status":
		return runKeyStatus(w, rest)
	case "rotate-kek":
		return runKeyRotateKEK(w, rest)
	case "shred-tenant":
		return runKeyShredTenant(w, rest)
	case "-h", "--help", "help":
		fmt.Fprint(w, keyUsageText())
		return nil
	default:
		return fmt.Errorf("unknown key subcommand %q\n\n%s", sub, keyUsageText())
	}
}

func keyUsageText() string {
	return `Usage:
  treedb-repo-mcp key status --keystore <path> [--json]
  treedb-repo-mcp key rotate-kek --keystore <path> [--old-kek-id <id>] --new-kek-id <id> (--old-kek-env <var> | --old-kek-file <path>) (--new-kek-env <var> | --new-kek-file <path>) [--json]
  treedb-repo-mcp key shred-tenant --keystore <path> --tenant <id> --confirm [--json]
`
}

func keyUsageError() error {
	return errors.New("key subcommand required (status, rotate-kek, shred-tenant)\n\n" + keyUsageText())
}

func runKeyStatus(w io.Writer, args []string) error {
	fs := flag.NewFlagSet("key status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var ksPath string
	var asJSON bool
	fs.StringVar(&ksPath, "keystore", "", "Path to keystore.json")
	fs.BoolVar(&asJSON, "json", false, "Emit JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ksPath = config.ExpandHomePath(ksPath)
	if ksPath == "" {
		return errors.New("key status: --keystore is required")
	}
	st, err := crypto.InspectKeyStore(ksPath)
	if err != nil {
		return err
	}
	if asJSON {
		raw, err := jsoncodec.MarshalIndent(st, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "%s\n", raw)
		return err
	}
	fmt.Fprintf(w, "Keystore:       %s\n", st.Path)
	fmt.Fprintf(w, "Default KEK ID: %s\n", st.DefaultKEKID)
	fmt.Fprintf(w, "Tenants:        %d\n", st.Tenants)
	fmt.Fprintf(w, "DEKs:           %d total (%d active, %d revoked)\n", st.TotalDEKs, st.ActiveDEKs, st.RevokedDEKs)
	for _, d := range st.DEKs {
		state := "active"
		if d.Revoked {
			state = "revoked"
		} else if !d.Active {
			state = "inactive"
		}
		fmt.Fprintf(w, "  - tenant=%s key_id=%s kek_id=%s alg=%s state=%s\n", d.TenantID, d.KeyID, d.KEKID, d.Alg, state)
	}
	return nil
}

func loadLocalKEKProvider(envVar, filePath, kekID, label string) (crypto.KeyProvider, error) {
	envVar = strings.TrimSpace(envVar)
	filePath = config.ExpandHomePath(filePath)
	if envVar != "" && filePath != "" {
		return nil, fmt.Errorf("key rotate-kek: specify only one of --%s-kek-env or --%s-kek-file", label, label)
	}
	if envVar != "" {
		return crypto.NewEnvKeyProviderWithKEKID(envVar, kekID)
	}
	if filePath != "" {
		return crypto.NewFileKeyProviderWithKEKID(filePath, kekID)
	}
	return nil, fmt.Errorf("key rotate-kek: one of --%s-kek-env or --%s-kek-file is required", label, label)
}

func runKeyRotateKEK(w io.Writer, args []string) error {
	fs := flag.NewFlagSet("key rotate-kek", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var (
		ksPath     string
		oldKEKID   string
		newKEKID   string
		oldKEKEnv  string
		newKEKEnv  string
		oldKEKFile string
		newKEKFile string
		asJSON     bool
	)
	fs.StringVar(&ksPath, "keystore", "", "Path to keystore.json")
	fs.StringVar(&oldKEKID, "old-kek-id", "", "Existing KEK ID to rotate from (defaults to keystore's default_kek_id)")
	fs.StringVar(&newKEKID, "new-kek-id", "", "Target KEK ID to rotate to")
	fs.StringVar(&oldKEKEnv, "old-kek-env", "", "Env var name holding the old 32-byte KEK (hex or base64)")
	fs.StringVar(&newKEKEnv, "new-kek-env", "", "Env var name holding the new 32-byte KEK (hex or base64)")
	fs.StringVar(&oldKEKFile, "old-kek-file", "", "Path to 0600 keyfile holding the old 32-byte KEK")
	fs.StringVar(&newKEKFile, "new-kek-file", "", "Path to 0600 keyfile holding the new 32-byte KEK")
	fs.BoolVar(&asJSON, "json", false, "Emit JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ksPath = config.ExpandHomePath(ksPath)
	if ksPath == "" {
		return errors.New("key rotate-kek: --keystore is required")
	}
	st, err := crypto.InspectKeyStore(ksPath)
	if err != nil {
		return err
	}
	oldKEKID = strings.TrimSpace(oldKEKID)
	if oldKEKID == "" {
		oldKEKID = strings.TrimSpace(st.DefaultKEKID)
	}
	newKEKID = strings.TrimSpace(newKEKID)
	if oldKEKID == "" {
		return errors.New("key rotate-kek: --old-kek-id is required (keystore has no default_kek_id)")
	}
	if newKEKID == "" {
		return errors.New("key rotate-kek: --new-kek-id is required")
	}
	if oldKEKID == newKEKID {
		return errors.New("key rotate-kek: --new-kek-id must differ from --old-kek-id")
	}

	oldProv, err := loadLocalKEKProvider(oldKEKEnv, oldKEKFile, oldKEKID, "old")
	if err != nil {
		return err
	}
	newProv, err := loadLocalKEKProvider(newKEKEnv, newKEKFile, newKEKID, "new")
	if err != nil {
		return err
	}
	multi, err := crypto.NewMultiKeyProvider(map[string]crypto.KeyProvider{
		oldKEKID: oldProv,
		newKEKID: newProv,
	})
	if err != nil {
		return err
	}
	ks, err := crypto.OpenKeyStore(ksPath, multi, oldKEKID)
	if err != nil {
		return err
	}
	rewrapped, err := ks.RewrapAllDEKs(context.Background(), oldKEKID, newKEKID)
	if err != nil {
		return err
	}
	if asJSON {
		raw, err := jsoncodec.MarshalIndent(map[string]any{
			"keystore":   ksPath,
			"old_kek_id": oldKEKID,
			"new_kek_id": newKEKID,
			"rewrapped":  rewrapped,
		}, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "%s\n", raw)
		return err
	}
	_, err = fmt.Fprintf(w, "Rotated KEK %q -> %q in %s (%d DEKs rewrapped)\n", oldKEKID, newKEKID, ksPath, rewrapped)
	return err
}

func runKeyShredTenant(w io.Writer, args []string) error {
	fs := flag.NewFlagSet("key shred-tenant", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var (
		ksPath   string
		tenantID string
		confirm  bool
		asJSON   bool
	)
	fs.StringVar(&ksPath, "keystore", "", "Path to keystore.json")
	fs.StringVar(&tenantID, "tenant", "", "Tenant ID to permanently crypto-shred")
	fs.BoolVar(&confirm, "confirm", false, "Required explicit confirmation to permanently destroy tenant DEKs")
	fs.BoolVar(&asJSON, "json", false, "Emit JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ksPath = config.ExpandHomePath(ksPath)
	tenantID = strings.TrimSpace(tenantID)
	if ksPath == "" {
		return errors.New("key shred-tenant: --keystore is required")
	}
	if tenantID == "" {
		return errors.New("key shred-tenant: --tenant is required")
	}
	if !confirm {
		return fmt.Errorf("key shred-tenant: refusing to permanently destroy DEKs for tenant %q without --confirm", tenantID)
	}
	revoked, err := crypto.ShredTenantInKeyStore(context.Background(), ksPath, tenantID)
	if err != nil {
		return err
	}
	if asJSON {
		raw, err := jsoncodec.MarshalIndent(map[string]any{
			"keystore":     ksPath,
			"tenant_id":    tenantID,
			"revoked_deks": revoked,
		}, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "%s\n", raw)
		return err
	}
	_, err = fmt.Fprintf(w, "Crypto-shredded tenant %q in %s (%d DEKs revoked)\n", tenantID, ksPath, revoked)
	return err
}
