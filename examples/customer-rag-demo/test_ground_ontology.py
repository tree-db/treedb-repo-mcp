#!/usr/bin/env python3
"""Unit tests for the Two-Tier Ontology-Grounded RAG pipeline (stdlib unittest)."""

from __future__ import annotations

import http.server
import json
import socketserver
import subprocess
import sys
import tempfile
import threading
import unittest
from pathlib import Path

DEMO_DIR = Path(__file__).resolve().parent
sys.path.insert(0, str(DEMO_DIR))

import ground_ontology as go_mod  # noqa: E402


class TestOntologyGrounding(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.ontology_path = DEMO_DIR / "ontology.json"
        cls.ontology = go_mod.OntologyIndex(json.loads(cls.ontology_path.read_text(encoding="utf-8")))

    def test_canonical_alias_unification(self) -> None:
        for alias in ("Acme Corp", "ACME", "Acme Industries LLC", "acct-acme", "acme corp"):
            rec = self.ontology.resolve_alias(alias)
            self.assertIsNotNone(rec, f"expected alias {alias!r} to resolve")
            self.assertEqual(rec["canonical_id"], "cust:acme")
            self.assertEqual(rec["type"], "Customer")

        for tier_alias in ("Enterprise Plus", "Ent+", "TIER-3", "Enterprise Global"):
            rec = self.ontology.resolve_alias(tier_alias)
            self.assertIsNotNone(rec, f"expected tier alias {tier_alias!r} to resolve")
            self.assertEqual(rec["canonical_id"], "tier:enterprise_plus")
            self.assertEqual(rec["type"], "ProductTier")

    def test_validate_triple_enforces_closed_schema(self) -> None:
        ok, triple, reason = self.ontology.validate_triple("Acme Corp", "SUBSCRIBES_TO", "Ent+")
        self.assertTrue(ok, reason)
        assert triple is not None
        self.assertEqual(triple["src"], "cust:acme")
        self.assertEqual(triple["dst"], "tier:enterprise_plus")

        # Unknown relation type rejected
        ok, _, reason = self.ontology.validate_triple("Acme Corp", "MENTIONED_WITH", "Globex")
        self.assertFalse(ok)
        self.assertIn("unknown relation", reason)

        # Unresolved alias rejected
        ok, _, reason = self.ontology.validate_triple("UnknownCo LLC", "SUBSCRIBES_TO", "Ent+")
        self.assertFalse(ok)
        self.assertIn("unresolved source alias", reason)

        # Domain/range violation rejected (ProductTier cannot OPENED_TICKET)
        ok, _, reason = self.ontology.validate_triple("Ent+", "OPENED_TICKET", "TKT-4419")
        self.assertFalse(ok)
        self.assertIn("domain violation", reason)

        # Unknown claimed entity type rejected
        ok, _, reason = self.ontology.validate_triple(
            "Acme Corp", "SUBSCRIBES_TO", "Ent+", src_type="Competitor", dst_type="ProductTier"
        )
        self.assertFalse(ok)
        self.assertIn("unknown source entity type", reason)

    def test_tier1_deterministic_grounding_and_zero_cross_account_leakage(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            corpus_dir = Path(tmp) / "workspace"
            subprocess.run(
                [sys.executable, str(DEMO_DIR / "generate_demo_corpus.py"), "--out", str(corpus_dir)],
                check=True,
                capture_output=True,
                text=True,
            )
            report = go_mod.run_pipeline(corpus_dir=corpus_dir, ontology_path=self.ontology_path)
            self.assertEqual(report["mode"], "tier1_deterministic_only")
            self.assertIn("cust:acme", report["nodes"])

            acme_aliases = set(report["nodes"]["cust:acme"]["aliases_seen"])
            self.assertTrue({"Acme Corp", "ACME", "Acme Industries LLC"}.issubset(acme_aliases))

            acme_edges = {(t["relation"], t["dst"]) for t in report["triples"] if t["src"] == "cust:acme"}
            self.assertIn(("HAS_CONTRACT", "contract:cnt-acme-2026"), acme_edges)
            self.assertIn(("HAS_RENEWAL", "renewal:ren-acme-2026q4"), acme_edges)
            self.assertIn(("SUBSCRIBES_TO", "tier:enterprise_plus"), acme_edges)
            self.assertIn(("OPENED_TICKET", "ticket:tkt-4419"), acme_edges)
            self.assertIn(("SPONSORED_BY", "sponsor:priya-nair"), acme_edges)

            # Ensure zero cross-account leakage (cust:acme must NOT link to Globex's ticket or sponsor)
            self.assertNotIn(("OPENED_TICKET", "ticket:tkt-4502"), acme_edges)
            self.assertNotIn(("SPONSORED_BY", "sponsor:marcus-vance"), acme_edges)

            for t in report["triples"]:
                self.assertTrue(t["source_file"])
                self.assertTrue(t["evidence_span"])
                self.assertGreater(t["confidence"], 0.0)
                self.assertEqual(t["extraction_tier"], "tier1_deterministic")

    def test_tier2_llm_hook_validates_and_rejects_hallucinations(self) -> None:
        # Spin up a local mock OpenAI-compatible /v1/chat/completions server.
        class MockHandler(http.server.BaseHTTPRequestHandler):
            def do_POST(self) -> None:  # noqa: N802
                length = int(self.headers.get("Content-Length", "0"))
                _ = self.rfile.read(length)
                mock_triples = {
                    "triples": [
                        # Valid triple (Aperture -> CNT-APERTURE-2026) with exact excerpt evidence
                        {
                            "src": "Aperture",
                            "src_type": "Customer",
                            "relation": "HAS_CONTRACT",
                            "dst": "CNT-APERTURE-2026",
                            "dst_type": "Contract",
                            "evidence_span": "Aperture contract CNT-APERTURE-2026",
                            "confidence": 0.91,
                        },
                        # Invalid invented evidence quote not in excerpt
                        {
                            "src": "Aperture",
                            "src_type": "Customer",
                            "relation": "HAS_CONTRACT",
                            "dst": "CNT-APERTURE-2026",
                            "dst_type": "Contract",
                            "evidence_span": "Aperture Semiconductor contract CNT-APERTURE-2026",
                            "confidence": 0.91,
                        },
                        # Invalid hallucinated relation type
                        {
                            "src": "Acme Corp",
                            "src_type": "Customer",
                            "relation": "COMPETES_WITH",
                            "dst": "Globex",
                            "dst_type": "Customer",
                            "evidence_span": "Unlike Globex, ACME...",
                            "confidence": 0.72,
                        },
                        # Invalid unresolved alias
                        {
                            "src": "HallucinatedCorp",
                            "src_type": "Customer",
                            "relation": "SUBSCRIBES_TO",
                            "dst": "Ent+",
                            "dst_type": "ProductTier",
                            "evidence_span": "HallucinatedCorp uses Ent+",
                            "confidence": 0.65,
                        },
                    ]
                }
                body = json.dumps(
                    {
                        "id": "chatcmpl-mock",
                        "choices": [{"message": {"role": "assistant", "content": json.dumps(mock_triples)}}],
                    }
                ).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, format: str, *args: object) -> None:  # noqa: A002
                return

        with socketserver.TCPServer(("127.0.0.1", 0), MockHandler) as httpd:
            port = httpd.server_address[1]
            thread = threading.Thread(target=httpd.serve_forever, daemon=True)
            thread.start()
            try:
                excerpts = [{"source_file": "docs/mock_note.md", "text": "Aperture contract CNT-APERTURE-2026"}]
                accepted, rejected = go_mod.extract_tier2_llm(
                    excerpts=excerpts,
                    ontology=self.ontology,
                    llm_url=f"http://127.0.0.1:{port}/v1",
                    llm_model="mock-model",
                )
            finally:
                httpd.shutdown()

        self.assertEqual(len(accepted), 1)
        self.assertEqual(accepted[0]["src"], "cust:aperture")
        self.assertEqual(accepted[0]["relation"], "HAS_CONTRACT")
        self.assertEqual(accepted[0]["dst"], "contract:cnt-aperture-2026")
        self.assertEqual(accepted[0]["extraction_tier"], "tier2_llm_validated")
        self.assertEqual(len(rejected), 3)


if __name__ == "__main__":
    unittest.main()
