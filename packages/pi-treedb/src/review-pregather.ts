import type { TreeDBClient } from "./client.js";
import type { ReviewCoverage } from "./review-coverage.js";

const FULL_SHA_RE = /\b([a-f0-9]{40})\b/gi;
const REVIEW_INTENT_RE = /\b(?:review|pull request|pr\s*#?\d+|base_ref|base commit)\b/i;
const REPO_SLUG_RE = /(?:repository|repo)\s*(?:=|:)?\s*[`"']?([a-z0-9_.-]+\/[a-z0-9_.-]+)[`"']?/i;
const MAX_DOSSIER_CHARS = 40_000;

export interface ReviewPregatherTarget {
  repo: string;
  baseRef: string;
  headRef: string;
}

export interface ReviewPregatherOptions {
  client: TreeDBClient;
  target: ReviewPregatherTarget;
  reviewCoverage?: ReviewCoverage;
  sessionId: string;
  signal?: AbortSignal;
  maxChars?: number;
}

/**
 * Extracts a commit-pinned review target (repo, baseRef, headRef) from a user
 * prompt. Returns undefined for non-review prompts or prompts without two
 * distinct 40-char commit SHAs.
 */
export function extractReviewTarget(
  prompt: string | undefined,
  fallbackRepo?: string,
): ReviewPregatherTarget | undefined {
  if (!prompt || !REVIEW_INTENT_RE.test(prompt)) return undefined;

  const baseLabeled = /(?:base_ref|base_sha|base commit|merge_base_sha|base)\s*(?:=|:|\s)?\s*[`"']?([a-f0-9]{40})[`"']?/i.exec(prompt)?.[1]?.toLowerCase();
  const headLabeled = /(?:head_ref|head_sha|head commit|head|(?<![a-z_])ref)\s*(?:=|:|\s)?\s*[`"']?([a-f0-9]{40})[`"']?/i.exec(prompt)?.[1]?.toLowerCase();

  // When both endpoints are explicitly labeled and identical (e.g. PR head is
  // already an ancestor of the target tip), the PR diff is empty — skip
  // pre-gather rather than falling back to another SHA such as target_sha.
  if (baseLabeled && headLabeled && baseLabeled === headLabeled) {
    return undefined;
  }

  let baseRef = baseLabeled;
  let headRef = headLabeled;
  if (!baseRef || !headRef || baseRef === headRef) {
    const shas: string[] = [];
    for (const m of prompt.matchAll(FULL_SHA_RE)) {
      const sha = m[1]!.toLowerCase();
      if (!shas.includes(sha)) shas.push(sha);
      if (shas.length >= 2) break;
    }
    if (shas.length < 2) return undefined;
    if (baseLabeled && !headLabeled) {
      const other = shas.find((s) => s !== baseLabeled);
      if (!other) return undefined;
      baseRef = baseLabeled;
      headRef = other;
    } else if (headLabeled && !baseLabeled) {
      const other = shas.find((s) => s !== headLabeled);
      if (!other) return undefined;
      baseRef = other;
      headRef = headLabeled;
    } else {
      baseRef = shas[0]!;
      headRef = shas[1]!;
    }
  }

  const repoMatch = REPO_SLUG_RE.exec(prompt);
  const repo = (repoMatch?.[1] ?? fallbackRepo ?? "").trim();
  if (!repo) return undefined;

  return {
    repo,
    baseRef,
    headRef,
  };
}

function isRecord(v: unknown): v is Record<string, unknown> {
  return Boolean(v) && typeof v === "object" && !Array.isArray(v);
}

function hasVerifiedSnapshot(
  parsed: Record<string, unknown> | undefined,
  baseRef: string,
  headRef: string,
): boolean {
  if (!parsed) return false;
  const snap = isRecord(parsed.snapshot) ? parsed.snapshot : undefined;
  if (!snap || snap.drift !== false) return false;
  if (typeof snap.base_commit !== "string" || snap.base_commit.toLowerCase() !== baseRef.toLowerCase()) {
    return false;
  }
  if (
    typeof snap.verified_commit !== "string" ||
    snap.verified_commit.toLowerCase() !== headRef.toLowerCase()
  ) {
    return false;
  }
  return true;
}

interface CoveredSpan {
  path: string;
  start: number;
  end: number;
}

function collectIndexedSpans(obj: Record<string, unknown> | undefined): CoveredSpan[] {
  if (!obj || !Array.isArray(obj.files)) return [];
  const spans: CoveredSpan[] = [];
  for (const raw of obj.files) {
    if (!isRecord(raw)) continue;
    if (raw.status !== "indexed") continue;
    if (typeof raw.path !== "string" || typeof raw.start_line !== "number" || typeof raw.end_line !== "number") continue;
    spans.push({ path: raw.path, start: raw.start_line, end: raw.end_line });
  }
  return spans;
}

function remapEvidenceRelations(
  list: unknown,
  indexMap: Map<number, number>,
): unknown {
  if (!Array.isArray(list)) return list;
  return list.map((item) => {
    if (!isRecord(item) || typeof item.file_index !== "number") return item;
    const mapped = indexMap.get(item.file_index);
    if (mapped !== undefined) {
      return mapped === item.file_index ? item : { ...item, file_index: mapped };
    }
    const { file_index: _dropped, ...rest } = item;
    return { ...rest, covered_in: "hunks" };
  });
}

function compactEvidencePayload(
  evidenceObj: Record<string, unknown> | undefined,
  rawText: string | undefined,
  hunkSpans: CoveredSpan[],
): string | undefined {
  if (!evidenceObj || !rawText) return undefined;
  const files = Array.isArray(evidenceObj.files) ? evidenceObj.files : [];
  const keptFiles: unknown[] = [];
  const indexMap = new Map<number, number>();
  for (let i = 0; i < files.length; i++) {
    const raw = files[i];
    const coveredByHunk =
      isRecord(raw) &&
      raw.status === "indexed" &&
      typeof raw.path === "string" &&
      typeof raw.start_line === "number" &&
      typeof raw.end_line === "number" &&
      hunkSpans.some(
        (h) => h.path === raw.path && h.start <= (raw.start_line as number) && h.end >= (raw.end_line as number),
      );
    if (!coveredByHunk) {
      indexMap.set(i, keptFiles.length);
      keptFiles.push(raw);
    }
  }

  const hasRelations =
    (Array.isArray(evidenceObj.relations) && evidenceObj.relations.length > 0) ||
    (Array.isArray(evidenceObj.callers) && evidenceObj.callers.length > 0) ||
    (Array.isArray(evidenceObj.wrappers) && evidenceObj.wrappers.length > 0) ||
    (isRecord(evidenceObj.evidence) &&
      ((Array.isArray(evidenceObj.evidence.relations) && evidenceObj.evidence.relations.length > 0) ||
        (Array.isArray(evidenceObj.evidence.callers) && evidenceObj.evidence.callers.length > 0)));

  if (keptFiles.length === 0 && !hasRelations) {
    return undefined;
  }
  if (keptFiles.length === files.length) {
    return rawText;
  }
  const compacted: Record<string, unknown> = {
    ...evidenceObj,
    files: keptFiles,
  };
  if (Array.isArray(evidenceObj.relations)) {
    compacted.relations = remapEvidenceRelations(evidenceObj.relations, indexMap);
  }
  if (Array.isArray(evidenceObj.callers)) {
    compacted.callers = remapEvidenceRelations(evidenceObj.callers, indexMap);
  }
  if (Array.isArray(evidenceObj.wrappers)) {
    compacted.wrappers = remapEvidenceRelations(evidenceObj.wrappers, indexMap);
  }
  if (isRecord(evidenceObj.evidence)) {
    compacted.evidence = {
      ...evidenceObj.evidence,
      ...(Array.isArray(evidenceObj.evidence.relations)
        ? { relations: remapEvidenceRelations(evidenceObj.evidence.relations, indexMap) }
        : {}),
      ...(Array.isArray(evidenceObj.evidence.callers)
        ? { callers: remapEvidenceRelations(evidenceObj.evidence.callers, indexMap) }
        : {}),
      ...(Array.isArray(evidenceObj.evidence.wrappers)
        ? { wrappers: remapEvidenceRelations(evidenceObj.evidence.wrappers, indexMap) }
        : {}),
    };
  }
  return JSON.stringify(compacted);
}

/**
 * Deterministically pre-gathers commit-pinned outline, changed hunks (up to 2
 * pages), and caller/wrapper evidence in parallel before Turn 1. Verified file
 * intervals that fit inside the dossier are credited into ReviewCoverage so
 * subsequent get_file_context calls omit already-delivered lines.
 */
export async function pregatherReviewDossier(
  opts: ReviewPregatherOptions,
): Promise<string | undefined> {
  const { client, target, reviewCoverage, sessionId, signal } = opts;
  const maxChars = opts.maxChars ?? MAX_DOSSIER_CHARS;
  const baseArgs = {
    repo: target.repo,
    base_ref: target.baseRef,
    ref: target.headRef,
  };

  const [outlineRes, hunks1Res, evidenceRes] = await Promise.all([
    client.callTool("review_context", { ...baseArgs, view: "outline" }, signal).catch(() => undefined),
    client.callTool("review_context", { ...baseArgs, view: "hunks" }, signal).catch(() => undefined),
    client.callTool("review_context", { ...baseArgs, view: "evidence" }, signal).catch(() => undefined),
  ]);

  const outlineObj = outlineRes && !outlineRes.isError && isRecord(outlineRes.parsed) ? outlineRes.parsed : undefined;
  const hunks1Obj = hunks1Res && !hunks1Res.isError && isRecord(hunks1Res.parsed) ? hunks1Res.parsed : undefined;
  const evidenceObj = evidenceRes && !evidenceRes.isError && isRecord(evidenceRes.parsed) ? evidenceRes.parsed : undefined;

  const validOutline = hasVerifiedSnapshot(outlineObj, target.baseRef, target.headRef) ? outlineRes!.text : undefined;
  const validHunks1 = hasVerifiedSnapshot(hunks1Obj, target.baseRef, target.headRef) ? hunks1Res!.text : undefined;
  const validEvidence = hasVerifiedSnapshot(evidenceObj, target.baseRef, target.headRef) ? evidenceRes!.text : undefined;

  if (!validOutline && !validHunks1 && !validEvidence) return undefined;

  // Optionally fetch hunks page 2 deterministically when page 1 has a continuation.
  let validHunks2: string | undefined;
  let hunks2Obj: Record<string, unknown> | undefined;
  let hunks2Offset = 0;
  if (
    validHunks1 &&
    hunks1Obj &&
    typeof hunks1Obj.next_offset === "number" &&
    Number.isSafeInteger(hunks1Obj.next_offset) &&
    hunks1Obj.next_offset > 0 &&
    typeof hunks1Obj.page_token === "string" &&
    hunks1Obj.page_token.trim().length > 0
  ) {
    hunks2Offset = hunks1Obj.next_offset;
    const hunks2Res = await client
      .callTool(
        "review_context",
        {
          ...baseArgs,
          view: "hunks",
          offset: hunks2Offset,
          page_token: hunks1Obj.page_token,
        },
        signal,
      )
      .catch(() => undefined);
    const parsed2 = hunks2Res && !hunks2Res.isError && isRecord(hunks2Res.parsed) ? hunks2Res.parsed : undefined;
    if (hasVerifiedSnapshot(parsed2, target.baseRef, target.headRef)) {
      validHunks2 = hunks2Res!.text;
      hunks2Obj = parsed2;
    }
  }

  const buildIntro = (views: string[]): string => {
    const skipClause = views.length > 0
      ? `For this verified (base_ref, head_ref) pair, do NOT re-call review_context(view=${views.join("/")}) at offset 0 (restart a view at 0 only if merge-base verification changes base_ref or its continuation is rejected for the same SHAs; else fetch omitted/next pages).`
      : "";
    return `TreeDB pre-gathered commit-verified review data below (delivered head lines are credited in review coverage). ${skipClause} Batch missing source reads via get_file_context(paths=[...]) and stop once changed hunks are verified.`;
  };
  const header = `<treedb-review-dossier repo="${target.repo}" base_ref="${target.baseRef}" head_ref="${target.headRef}">`;
  const footer = "</treedb-review-dossier>";
  const worstCaseIntro = buildIntro(["\"outline\"", "\"hunks\"", "\"evidence\""]);
  let used = header.length + 1 + worstCaseIntro.length + 1 + footer.length;
  const bodySections: string[] = [];
  const appendSection = (tag: string, body: string | undefined): boolean => {
    if (!body) return false;
    const block = `<${tag}>\n${body}\n</${tag}>`;
    if (used + block.length + 1 > maxChars) return false;
    bodySections.push(block);
    used += block.length + 1;
    return true;
  };

  const includedOutline = appendSection("outline", validOutline);
  const includedHunks1 = appendSection("hunks-page-1", validHunks1);
  const includedHunks2 = appendSection("hunks-page-2", validHunks2);

  const deliveredHunkSpans: CoveredSpan[] = [
    ...(includedHunks1 ? collectIndexedSpans(hunks1Obj) : []),
    ...(includedHunks2 ? collectIndexedSpans(hunks2Obj) : []),
  ];
  const compactEvidence = compactEvidencePayload(evidenceObj, validEvidence, deliveredHunkSpans);
  const includedEvidence = appendSection("evidence-page-1", compactEvidence);
  if (bodySections.length === 0) return undefined;

  const deliveredViews: string[] = [];
  if (includedOutline) deliveredViews.push("\"outline\"");
  if (includedHunks1) deliveredViews.push("\"hunks\"");
  if (includedEvidence) deliveredViews.push("\"evidence\"");
  const intro = buildIntro(deliveredViews);
  const sections: string[] = [header, intro, ...bodySections, footer];

  // Pre-credit ONLY verified hunks & evidence sections that actually fit in the dossier.
  if (reviewCoverage) {
    const gen = reviewCoverage.enterSession(sessionId);
    if (includedHunks1 && hunks1Obj) {
      reviewCoverage.observeEvidenceResult(
        { view: "hunks", generation: gen, repo: target.repo, baseRef: target.baseRef, headRef: target.headRef, offset: 0 },
        sessionId,
        hunks1Obj,
      );
    }
    if (includedHunks2 && hunks2Obj) {
      reviewCoverage.observeEvidenceResult(
        { view: "hunks", generation: gen, repo: target.repo, baseRef: target.baseRef, headRef: target.headRef, offset: hunks2Offset },
        sessionId,
        hunks2Obj,
      );
    }
    if (includedEvidence && evidenceObj) {
      reviewCoverage.observeEvidenceResult(
        { view: "evidence", generation: gen, repo: target.repo, baseRef: target.baseRef, headRef: target.headRef, offset: 0 },
        sessionId,
        evidenceObj,
      );
    }
  }

  return sections.join("\n");
}
