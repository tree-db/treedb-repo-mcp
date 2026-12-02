#!/usr/bin/env python3
"""Unit tests for incremental --engines / --merge-into support in benchmark harnesses."""

import copy
import importlib.util
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent


def load_module(name: str, rel_path: str):
    spec = importlib.util.spec_from_file_location(name, ROOT / rel_path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


compare_mod = load_module("run_compare", "vs-codegraph-codedb/run_compare.py")
survival_mod = load_module("run_laptop_survival", "laptop-survival/run_laptop_survival.py")


class IncrementalMergeTests(unittest.TestCase):
    def test_compare_merge_preserves_unselected_engines_verbatim(self):
        existing = {
            "host": {"hostname": "host185", "timestamp_utc": "2026-12-01T21:32:38Z"},
            "versions": {"treedb": "0.9.0", "codegraph": "1.6.7", "codedb": "0.2.5864", "xerj": "rc.105"},
            "iters": 15,
            "corpora": [
                {
                    "corpus": {"name": "treedb-repo-mcp", "head_sha": "ae30014", "tracked_files": 187},
                    "tools": {
                        "treedb": {"cold_index_s": 0.912, "disk_mib": 12.01},
                        "codegraph": {"cold_index_s": 3.45, "disk_mib": 12.16},
                        "codedb": {"cold_index_s": 1.11, "disk_mib": 5.84},
                        "xerj": {"cold_index_s": 1.88, "disk_mib": 2.3},
                    },
                }
            ],
        }
        snapshot_before = copy.deepcopy(existing)
        new_run = {
            "host": {"hostname": "host185", "timestamp_utc": "2026-12-02T01:00:00Z"},
            "versions": {"codebase_memory": "codebase-memory-mcp 0.12.1"},
            "iters": 15,
            "corpora": [
                {
                    "corpus": {"name": "treedb-repo-mcp", "head_sha": "ae30014", "tracked_files": 187},
                    "tools": {
                        "codebase_memory": {"cold_index_s": 2.1, "disk_mib": 26.0},
                        "codebase_memory_mcp_rpc": {"cold_index_s": 2.1, "disk_mib": 26.0},
                    },
                }
            ],
        }
        merged = compare_mod.merge_compare_results(existing, new_run, ["codebase_memory"])
        self.assertEqual(existing, snapshot_before, "merge must not mutate existing input")
        self.assertEqual(merged["versions"]["treedb"], "0.9.0")
        self.assertEqual(merged["versions"]["codebase_memory"], "codebase-memory-mcp 0.12.1")
        tools = merged["corpora"][0]["tools"]
        for preserved in ("treedb", "codegraph", "codedb", "xerj"):
            self.assertEqual(tools[preserved], snapshot_before["corpora"][0]["tools"][preserved])
        self.assertIn("codebase_memory", tools)
        self.assertIn("codebase_memory_mcp_rpc", tools)

    def test_survival_merge_preserves_unselected_engines_across_tiers(self):
        existing = {
            "host": {"hostname": "host185", "timestamp_utc": "2026-12-01T21:44:55Z"},
            "versions": {"treedb": "0.9.0", "codegraph": "1.6.7"},
            "tiers": [
                {
                    "memory_max": "4G",
                    "memory_swap_max": "0",
                    "corpora": [
                        {
                            "corpus": {"name": "kubernetes", "head_sha": "4738781f"},
                            "tools": {
                                "treedb_warm_rpc": {"survived_cap": True, "cold_index_s": 74.3},
                                "codegraph": {"survived_cap": False, "oom_killed": True},
                            },
                        }
                    ],
                },
                {
                    "memory_max": "24G",
                    "memory_swap_max": "0",
                    "corpora": [
                        {
                            "corpus": {"name": "linux", "head_sha": "19cc08c1a"},
                            "tools": {
                                "treedb_warm_rpc": {"survived_cap": True, "cold_index_s": 141.0},
                            },
                        }
                    ],
                },
            ],
        }
        new_run = {
            "host": {"hostname": "host185", "timestamp_utc": "2026-12-02T01:10:00Z"},
            "versions": {"codebase_memory": "codebase-memory-mcp 0.12.1"},
            "tiers": [
                {
                    "memory_max": "4G",
                    "memory_swap_max": "0",
                    "corpora": [
                        {
                            "corpus": {"name": "kubernetes", "head_sha": "4738781f"},
                            "tools": {"codebase_memory": {"survived_cap": True, "cold_index_s": 95.0}},
                        }
                    ],
                },
                {
                    "memory_max": "24G",
                    "memory_swap_max": "0",
                    "corpora": [
                        {
                            "corpus": {"name": "linux", "head_sha": "19cc08c1a"},
                            "tools": {"codebase_memory": {"survived_cap": True, "cold_index_s": 210.0}},
                        }
                    ],
                },
            ],
        }
        merged = survival_mod.merge_survival_results(existing, new_run, ["codebase_memory"])
        self.assertEqual(merged["versions"]["codebase_memory"], "codebase-memory-mcp 0.12.1")
        self.assertEqual(merged["tiers"][0]["corpora"][0]["tools"]["treedb_warm_rpc"], existing["tiers"][0]["corpora"][0]["tools"]["treedb_warm_rpc"])
        self.assertEqual(merged["tiers"][0]["corpora"][0]["tools"]["codegraph"], existing["tiers"][0]["corpora"][0]["tools"]["codegraph"])
        self.assertEqual(merged["tiers"][0]["corpora"][0]["tools"]["codebase_memory"]["cold_index_s"], 95.0)
        self.assertEqual(merged["tiers"][1]["corpora"][0]["tools"]["codebase_memory"]["cold_index_s"], 210.0)

    def test_parse_engines_validation(self):
        self.assertEqual(compare_mod.parse_engines("codebase_memory", {"codebase_memory": "/bin/cbm"}), ["codebase_memory"])
        with self.assertRaises(ValueError):
            compare_mod.parse_engines("bogus_engine", {})


if __name__ == "__main__":
    unittest.main()
