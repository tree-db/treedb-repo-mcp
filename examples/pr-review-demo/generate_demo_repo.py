#!/usr/bin/env python3
"""Generate a synthetic Go git repository with a main branch and a feature PR commit.

Used by run_pr_review_demo.sh to demonstrate commit-exact PR inspection via treedb-repo-mcp:
  - main branch (base_sha): pricing/pricing.go defines CalculatePricing; callers exist in
    checkout/checkout.go, invoice/invoice.go, api/handler.go (2-hop), and pricing/pricing_test.go.
  - feature PR branch (pr_sha): modifies CalculatePricing in pricing/pricing.go and updates
    checkout/checkout.go while leaving invoice/invoice.go untouched — creating a realistic
    blast-radius + architectural-invariant drift review scenario.

Pure Python 3 standard library; no external dependencies.
"""

import argparse
import json
import os
import subprocess
from pathlib import Path


GO_MOD = """\
module example.com/billing

go 1.22
"""

PRICING_BASE = """\
package pricing

import "fmt"

// CalculatePricing computes the total subscription charge in integer cents.
// Rounding parity invariant: all downstream quote and invoice callers must
// receive deterministic integer cent totals using half-up seat tier discounts.
func CalculatePricing(baseCents int64, seats int, tier string) (int64, error) {
\tif baseCents <= 0 || seats <= 0 {
\t\treturn 0, fmt.Errorf("pricing: invalid inputs base=%d seats=%d", baseCents, seats)
\t}
\tsubtotal := baseCents * int64(seats)
\tdiscountPct := ApplyVolumeDiscount(seats, tier)
\tdiscount := (subtotal*int64(discountPct) + 50) / 100
\treturn subtotal - discount, nil
}

// ApplyVolumeDiscount returns the whole-number percentage discount for a tier.
func ApplyVolumeDiscount(seats int, tier string) int {
\tswitch tier {
\tcase "enterprise":
\t\tif seats >= 250 {
\t\t\treturn 20
\t\t}
\t\treturn 12
\tcase "growth":
\t\tif seats >= 50 {
\t\t\treturn 8
\t\t}
\t\treturn 0
\tdefault:
\t\treturn 0
\t}
}
"""

PRICING_PR = """\
package pricing

import "fmt"

// NormalizeSeatCount clamps seat counts to billing-block minimums.
func NormalizeSeatCount(seats int, tier string) int {
\tif tier == "enterprise" && seats < 25 {
\t\treturn 25
\t}
\treturn seats
}

// CalculatePricing computes the total subscription charge in integer cents.
// PR change: applies enterprise minimum seat normalization and switches
// discount rounding from half-up to floor division (may diverge from invoices).
func CalculatePricing(baseCents int64, seats int, tier string) (int64, error) {
\tif baseCents <= 0 || seats <= 0 {
\t\treturn 0, fmt.Errorf("pricing: invalid inputs base=%d seats=%d", baseCents, seats)
\t}
\tbilledSeats := NormalizeSeatCount(seats, tier)
\tsubtotal := baseCents * int64(billedSeats)
\tdiscountPct := ApplyVolumeDiscount(billedSeats, tier)
\t// Floor division introduces a potential 1-cent rounding drift vs invoice ledger.
\tdiscount := (subtotal * int64(discountPct)) / 100
\treturn subtotal - discount, nil
}

// ApplyVolumeDiscount returns the whole-number percentage discount for a tier.
func ApplyVolumeDiscount(seats int, tier string) int {
\tswitch tier {
\tcase "enterprise":
\t\tif seats >= 250 {
\t\t\treturn 20
\t\t}
\t\treturn 12
\tcase "growth":
\t\tif seats >= 50 {
\t\t\treturn 8
\t\t}
\t\treturn 0
\tdefault:
\t\treturn 0
\t}
}
"""

CHECKOUT_BASE = """\
package checkout

import "example.com/billing/pricing"

// QuoteSummary represents a customer-facing checkout quote.
type QuoteSummary struct {
\tTier       string
\tSeats      int
\tTotalCents int64
}

// BuildCheckoutQuote delegates price computation to pricing.CalculatePricing.
func BuildCheckoutQuote(baseCents int64, seats int, tier string) (QuoteSummary, error) {
\ttotal, err := pricing.CalculatePricing(baseCents, seats, tier)
\tif err != nil {
\t\treturn QuoteSummary{}, err
\t}
\treturn QuoteSummary{Tier: tier, Seats: seats, TotalCents: total}, nil
}
"""

CHECKOUT_PR = """\
package checkout

import "example.com/billing/pricing"

// QuoteSummary represents a customer-facing checkout quote.
type QuoteSummary struct {
\tTier        string
\tBilledSeats int
\tTotalCents  int64
}

// BuildCheckoutQuote delegates price computation to pricing.CalculatePricing.
func BuildCheckoutQuote(baseCents int64, seats int, tier string) (QuoteSummary, error) {
\tbilled := pricing.NormalizeSeatCount(seats, tier)
\ttotal, err := pricing.CalculatePricing(baseCents, billed, tier)
\tif err != nil {
\t\treturn QuoteSummary{}, err
\t}
\treturn QuoteSummary{Tier: tier, BilledSeats: billed, TotalCents: total}, nil
}
"""

INVOICE_GO = """\
package invoice

import (
\t"fmt"

\t"example.com/billing/pricing"
)

// RenderInvoiceTotal calculates the authoritative ledger charge for an invoice.
func RenderInvoiceTotal(baseCents int64, seats int, tier string) (int64, error) {
\treturn pricing.CalculatePricing(baseCents, seats, tier)
}

// GenerateMonthlyStatement formats a monthly billing statement line item.
func GenerateMonthlyStatement(accountID string, baseCents int64, seats int, tier string) (string, error) {
\ttotal, err := RenderInvoiceTotal(baseCents, seats, tier)
\tif err != nil {
\t\treturn "", err
\t}
\treturn fmt.Sprintf("account=%s tier=%s seats=%d total_cents=%d", accountID, tier, seats, total), nil
}
"""

API_HANDLER_GO = """\
package api

import (
\t"fmt"

\t"example.com/billing/checkout"
)

// HandleQuoteRequest serves the HTTP quote endpoint using checkout.BuildCheckoutQuote.
func HandleQuoteRequest(baseCents int64, seats int, tier string) (string, error) {
\tquote, err := checkout.BuildCheckoutQuote(baseCents, seats, tier)
\tif err != nil {
\t\treturn "", err
\t}
\treturn fmt.Sprintf("tier=%s total_cents=%d", quote.Tier, quote.TotalCents), nil
}
"""

PRICING_TEST_GO = """\
package pricing

import "testing"

func TestCalculatePricing(t *testing.T) {
\tgot, err := CalculatePricing(10000, 100, "enterprise")
\tif err != nil {
\t\tt.Fatalf("unexpected error: %v", err)
\t}
\tif got <= 0 {
\t\tt.Fatalf("expected positive total, got %d", got)
\t}
}
"""


def run_git(repo: Path, *args: str) -> str:
    env = os.environ.copy()
    for var in (
        "GIT_DIR",
        "GIT_WORK_TREE",
        "GIT_INDEX_FILE",
        "GIT_OBJECT_DIRECTORY",
        "GIT_ALTERNATE_OBJECT_DIRECTORIES",
        "GIT_COMMON_DIR",
    ):
        env.pop(var, None)
    env.setdefault("GIT_AUTHOR_NAME", "Demo Author")
    env.setdefault("GIT_AUTHOR_EMAIL", "demo@example.com")
    env.setdefault("GIT_COMMITTER_NAME", "Demo Author")
    env.setdefault("GIT_COMMITTER_EMAIL", "demo@example.com")
    proc = subprocess.run(
        ["git", *args],
        cwd=str(repo),
        env=env,
        check=True,
        capture_output=True,
        text=True,
    )
    return proc.stdout.strip()


def write_text(path: Path, content: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8")


def main() -> None:
    parser = argparse.ArgumentParser(description="Generate synthetic Go git repo for PR review demo.")
    parser.add_argument("--out", required=True, help="Output directory for the git repository")
    parser.add_argument("--meta-out", default="", help="Optional path to write JSON metadata")
    args = parser.parse_args()

    repo = Path(args.out).resolve()
    repo.mkdir(parents=True, exist_ok=True)

    run_git(repo, "init", "-b", "main")
    run_git(repo, "config", "user.name", "Demo Author")
    run_git(repo, "config", "user.email", "demo@example.com")

    # Base commit on main
    write_text(repo / "go.mod", GO_MOD)
    write_text(repo / "pricing/pricing.go", PRICING_BASE)
    write_text(repo / "pricing/pricing_test.go", PRICING_TEST_GO)
    write_text(repo / "checkout/checkout.go", CHECKOUT_BASE)
    write_text(repo / "invoice/invoice.go", INVOICE_GO)
    write_text(repo / "api/handler.go", API_HANDLER_GO)

    run_git(repo, "add", ".")
    run_git(repo, "commit", "-m", "feat: initial billing pricing, checkout, invoice, and API services")
    base_sha = run_git(repo, "rev-parse", "HEAD")

    # Feature PR branch commit
    pr_branch = "feat/tiered-pricing-rounding"
    run_git(repo, "checkout", "-b", pr_branch)
    write_text(repo / "pricing/pricing.go", PRICING_PR)
    write_text(repo / "checkout/checkout.go", CHECKOUT_PR)
    run_git(repo, "add", "pricing/pricing.go", "checkout/checkout.go")
    run_git(repo, "commit", "-m", "feat(pricing): add enterprise seat minimum and adjust discount rounding")
    pr_sha = run_git(repo, "rev-parse", "HEAD")

    # Return working tree to main so the daemon indexes main while PR commits are queried commit-exact via ref=<pr_sha>
    run_git(repo, "checkout", "main")

    meta = {
        "repo_dir": str(repo),
        "base_branch": "main",
        "base_sha": base_sha,
        "pr_branch": pr_branch,
        "pr_sha": pr_sha,
        "changed_files": ["pricing/pricing.go", "checkout/checkout.go"],
        "target_symbol": "CalculatePricing",
    }
    if args.meta_out:
        Path(args.meta_out).write_text(json.dumps(meta, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(meta, indent=2))


if __name__ == "__main__":
    main()
