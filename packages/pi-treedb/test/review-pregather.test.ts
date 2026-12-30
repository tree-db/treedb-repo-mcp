import test from "node:test";
import assert from "node:assert/strict";
import { extractReviewTarget, pregatherReviewDossier } from "../src/review-pregather.js";
import { ReviewCoverage } from "../src/review-coverage.js";
import type { TreeDBClient } from "../src/client.js";

const BASE = "86fb69bec0fb5393068efe9327bf6a7c29257c73";
const HEAD = "86c803e74f98e39a941084f95e8c2d9a117833d3";

test("extractReviewTarget parses commit-pinned review prompts and ignores non-review prompts", () => {
  const target = extractReviewTarget(
    `Review pull request #490 in repository \`tree-db/treedb\` comparing base commit \`${BASE}\` to head commit \`${HEAD}\`.`,
  );
  assert.deepEqual(target, { repo: "tree-db/treedb", baseRef: BASE, headRef: HEAD });

  const fallback = extractReviewTarget(`Review PR #490 (${BASE}..${HEAD})`, "tree-db/treedb");
  assert.deepEqual(fallback, { repo: "tree-db/treedb", baseRef: BASE, headRef: HEAD });

  assert.equal(extractReviewTarget(`Explain commit ${BASE} and ${HEAD}`), undefined);
  assert.equal(extractReviewTarget(`Review pull request #490 at ${HEAD}`, "tree-db/treedb"), undefined);

  // Equal explicitly labeled base_sha and head_sha (PR head already in target)
  // must skip pre-gather rather than pairing target_sha with head_sha.
  const TARGET_TIP = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
  assert.equal(
    extractReviewTarget(
      `Review pull request #490 in repository \`tree-db/treedb\` (target_sha=${TARGET_TIP}, base_sha=${HEAD}, head_sha=${HEAD}).`,
    ),
    undefined,
  );
});

test("pregatherReviewDossier fetches outline/hunks/evidence in parallel, verifies snapshot, and pre-credits ReviewCoverage", async () => {
  const seenViews: string[] = [];
  const fakeClient = {
    async callTool(name: string, args: Record<string, unknown>) {
      assert.equal(name, "review_context");
      const view = String(args.view);
      seenViews.push(view);
      const snap = { drift: false, base_commit: BASE, verified_commit: HEAD };
      if (view === "outline") {
        const parsed = { repo: "tree-db/treedb", view: "outline", snapshot: snap, counts: { files: 1 } };
        return { parsed, text: JSON.stringify(parsed), isError: false, responseBytes: 120, staleMemories: 0 };
      }
      if (view === "hunks") {
        const parsed = {
          repo: "tree-db/treedb",
          view: "hunks",
          base_ref: BASE,
          head_ref: HEAD,
          snapshot: snap,
          offset: 0,
          files: [
            {
              path: "engine/db/vacuum_online.go",
              ref: HEAD,
              start_line: 10,
              end_line: 12,
              total_lines: 100,
              status: "indexed",
              content: "a\nb\nc",
            },
          ],
        };
        return { parsed, text: JSON.stringify(parsed), isError: false, responseBytes: 240, staleMemories: 0 };
      }
      const parsed = {
        repo: "tree-db/treedb",
        view: "evidence",
        base_ref: BASE,
        head_ref: HEAD,
        snapshot: snap,
        offset: 0,
        relations: [{ kind: "caller", caller: "Rebuild", callee: "vacuumBuild", path: "engine/db/caller.go", line: 42 }],
        files: [
          {
            path: "engine/db/vacuum_online.go",
            ref: HEAD,
            start_line: 10,
            end_line: 12,
            total_lines: 100,
            status: "indexed",
            content: "a\nb\nc",
          },
          {
            path: "engine/db/caller.go",
            ref: HEAD,
            start_line: 40,
            end_line: 42,
            total_lines: 90,
            status: "indexed",
            content: "x\ny\nz",
          },
        ],
      };
      return { parsed, text: JSON.stringify(parsed), isError: false, responseBytes: 260, staleMemories: 0 };
    },
  } as unknown as TreeDBClient;

  const coverage = new ReviewCoverage();
  const dossier = await pregatherReviewDossier({
    client: fakeClient,
    target: { repo: "tree-db/treedb", baseRef: BASE, headRef: HEAD },
    reviewCoverage: coverage,
    sessionId: "sess-pregather-1",
  });

  assert.ok(dossier && dossier.includes("<treedb-review-dossier"));
  assert.ok(
    dossier.includes(
      "restart a view at 0 only if merge-base verification changes base_ref or its continuation is rejected for the same SHAs",
    ),
  );
  assert.ok(dossier.includes("<outline>") && dossier.includes("<hunks-page-1>") && dossier.includes("<evidence-page-1>"));
  // Duplicate span from vacuum_online.go:10-12 should be stripped from <evidence-page-1> while caller.go is kept.
  const evBlock = dossier.slice(dossier.indexOf("<evidence-page-1>"), dossier.indexOf("</evidence-page-1>"));
  assert.ok(evBlock.includes("engine/db/caller.go"));
  assert.ok(!evBlock.includes("engine/db/vacuum_online.go"));
  assert.deepEqual(seenViews.sort(), ["evidence", "hunks", "outline"]);

  // Verify lines 10..12 were pre-credited into ReviewCoverage.
  const gen = coverage.enterSession("sess-pregather-1");
  const prep = coverage.prepare(
    { repo: "tree-db/treedb", ref: HEAD, path: "engine/db/vacuum_online.go", start_line: 10, end_line: 20, max_bytes: 16384 },
    gen,
    { boundRanges: true },
  );
  assert.equal(prep.kind, "ready");
  if (prep.kind === "ready") {
    assert.deepEqual(prep.read.requests[0], { path: "engine/db/vacuum_online.go", start: 13, end: 20 });
  }
});

test("pregatherReviewDossier omits empty evidence and does not credit sections dropped by maxChars", async () => {
  const snap = { drift: false, base_commit: BASE, verified_commit: HEAD };
  const fakeClient = {
    async callTool(_name: string, args: Record<string, unknown>) {
      const view = String(args.view);
      if (view === "outline") {
        const parsed = { repo: "tree-db/treedb", view: "outline", snapshot: snap, counts: { files: 1 } };
        return { parsed, text: JSON.stringify(parsed), isError: false, responseBytes: 100, staleMemories: 0 };
      }
      if (view === "hunks") {
        const parsed = {
          repo: "tree-db/treedb",
          view: "hunks",
          base_ref: BASE,
          head_ref: HEAD,
          snapshot: snap,
          offset: 0,
          files: [
            {
              path: "engine/db/big.go",
              ref: HEAD,
              start_line: 1,
              end_line: 2,
              total_lines: 10,
              status: "indexed",
              content: "x".repeat(500) + "\n" + "y".repeat(500),
            },
          ],
        };
        return { parsed, text: JSON.stringify(parsed), isError: false, responseBytes: 1200, staleMemories: 0 };
      }
      const parsed = { repo: "tree-db/treedb", view: "evidence", base_ref: BASE, head_ref: HEAD, snapshot: snap, offset: 0, files: [] };
      return { parsed, text: JSON.stringify(parsed), isError: false, responseBytes: 100, staleMemories: 0 };
    },
  } as unknown as TreeDBClient;

  const coverage = new ReviewCoverage();
  const dossier = await pregatherReviewDossier({
    client: fakeClient,
    target: { repo: "tree-db/treedb", baseRef: BASE, headRef: HEAD },
    reviewCoverage: coverage,
    sessionId: "sess-tight-cap",
    maxChars: 900, // fits outline, drops hunks
  });

  assert.ok(dossier && dossier.includes("<outline>"));
  assert.ok(!dossier.includes("<hunks-page-1>"));
  assert.ok(!dossier.includes("<evidence-page-1>"));
  assert.ok(dossier.includes("view=\"outline\""));
  assert.ok(!dossier.includes("view=\"outline\"/\"hunks\""));

  const gen = coverage.enterSession("sess-tight-cap");
  const prep = coverage.prepare(
    { repo: "tree-db/treedb", ref: HEAD, path: "engine/db/big.go", start_line: 1, end_line: 5, max_bytes: 16384 },
    gen,
    { boundRanges: true },
  );
  assert.equal(prep.kind, "ready");
  if (prep.kind === "ready") {
    // Since hunks-page-1 was dropped by maxChars, lines 1..2 MUST NOT have been credited!
    assert.deepEqual(prep.read.requests[0], { path: "engine/db/big.go", start: 1, end: 5 });
  }
});

test("extractReviewTarget respects explicit head/base labels even when reversed", () => {
  const reversed = extractReviewTarget(
    `Review repo \`tree-db/treedb\` head commit \`${HEAD}\` against base commit \`${BASE}\`.`,
  );
  assert.deepEqual(reversed, { repo: "tree-db/treedb", baseRef: BASE, headRef: HEAD });
});
