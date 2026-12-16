import { SpanKind, SpanStatusCode, trace, type Tracer } from "@opentelemetry/api";

export const INSTRUMENTATION_NAME = "@snissn/pi-treedb";
export const INSTRUMENTATION_VERSION = "0.3.0";

export interface ToolCallObservation {
  piToolName: string;
  mcpToolName: string;
  latencyMs: number;
  responseBytes: number;
  estimatedTokens: number;
  autoPinnedRef: boolean;
  codemodeNested?: boolean;
  verifiedCommit?: string;
  baseCommit?: string;
  overlayFiles?: number;
  drift?: boolean;
  staleMemories?: number;
  isError: boolean;
}

export interface CompletedToolCallInput {
  piToolName: string;
  mcpToolName: string;
  latencyMs: number;
  responseBytes: number;
  autoPinnedRef: boolean;
  codemodeNested?: boolean;
  verifiedCommit?: string;
  baseCommit?: string;
  overlayFiles?: number;
  drift?: boolean;
  staleMemories?: number;
  isError: boolean;
  errorMessage?: string;
  startTimeMs?: number;
  endTimeMs?: number;
}

export interface TelemetrySummary {
  totalCalls: number;
  errorCalls: number;
  verifiedCommitCalls: number;
  overlayCalls: number;
  staleMemoryWarnings: number;
  totalResponseBytes: number;
  totalEstimatedTokens: number;
  p50LatencyMs: number;
  p95LatencyMs: number;
  byTool: Record<string, number>;
}

export function estimateTokens(bytes: number): number {
  if (bytes <= 0) return 0;
  return Math.ceil(bytes / 4);
}

function percentile(sorted: number[], p: number): number {
  if (sorted.length === 0) return 0;
  const idx = Math.min(sorted.length - 1, Math.max(0, Math.ceil((p / 100) * sorted.length) - 1));
  return sorted[idx] ?? 0;
}

/**
 * Records local session metrics and emits OpenTelemetry spans through the
 * active global TracerProvider (composing seamlessly with pi-otel or any
 * OTLP SDK registered in the Pi runtime).
 */
export class SessionTelemetry {
  private readonly latencies: number[] = [];
  private readonly byTool = new Map<string, number>();
  private totalCalls = 0;
  private errorCalls = 0;
  private verifiedCommitCalls = 0;
  private overlayCalls = 0;
  private staleMemoryWarnings = 0;
  private totalResponseBytes = 0;
  private totalEstimatedTokens = 0;

  private getTracer(): Tracer {
    return trace.getTracer(INSTRUMENTATION_NAME, INSTRUMENTATION_VERSION);
  }

  async traceToolCall<T>(
    piToolName: string,
    mcpToolName: string,
    autoPinnedRef: boolean,
    fn: () => Promise<{
      result: T;
      responseBytes: number;
      verifiedCommit?: string;
      baseCommit?: string;
      overlayFiles?: number;
      drift?: boolean;
      staleMemories?: number;
      isError?: boolean;
    }>,
  ): Promise<T> {
    const tracer = this.getTracer();
    const started = performance.now();

    return tracer.startActiveSpan(
      `treedb.mcp.${mcpToolName}`,
      {
        kind: SpanKind.CLIENT,
        attributes: {
          "gen_ai.tool.name": piToolName,
          "treedb.mcp.tool": mcpToolName,
          "treedb.auto_pinned_ref": autoPinnedRef,
        },
      },
      async (span) => {
        try {
          const out = await fn();
          const latencyMs = Math.max(0, performance.now() - started);
          const estTokens = estimateTokens(out.responseBytes);
          const isError = Boolean(out.isError);

          span.setAttribute("treedb.latency_ms", Number(latencyMs.toFixed(2)));
          span.setAttribute("treedb.response_bytes", out.responseBytes);
          span.setAttribute("treedb.estimated_tokens", estTokens);
          span.setAttribute("treedb.error", isError);
          if (out.verifiedCommit) {
            span.setAttribute("treedb.verified_commit", out.verifiedCommit);
          }
          if (out.baseCommit) {
            span.setAttribute("treedb.base_commit", out.baseCommit);
          }
          if (typeof out.overlayFiles === "number") {
            span.setAttribute("treedb.overlay_files", out.overlayFiles);
          }
          if (typeof out.drift === "boolean") {
            span.setAttribute("treedb.drift", out.drift);
          }
          if (typeof out.staleMemories === "number" && out.staleMemories > 0) {
            span.setAttribute("treedb.stale_memories", out.staleMemories);
          }
          span.setStatus({ code: isError ? SpanStatusCode.ERROR : SpanStatusCode.OK });

          this.record({
            piToolName,
            mcpToolName,
            latencyMs,
            responseBytes: out.responseBytes,
            estimatedTokens: estTokens,
            autoPinnedRef,
            verifiedCommit: out.verifiedCommit,
            baseCommit: out.baseCommit,
            overlayFiles: out.overlayFiles,
            drift: out.drift,
            staleMemories: out.staleMemories,
            isError,
          });

          return out.result;
        } catch (err) {
          const latencyMs = Math.max(0, performance.now() - started);
          span.setAttribute("treedb.latency_ms", Number(latencyMs.toFixed(2)));
          span.setAttribute("treedb.error", true);
          span.recordException(err instanceof Error ? err : new Error(String(err)));
          span.setStatus({
            code: SpanStatusCode.ERROR,
            message: err instanceof Error ? err.message : String(err),
          });
          this.record({
            piToolName,
            mcpToolName,
            latencyMs,
            responseBytes: 0,
            estimatedTokens: 0,
            autoPinnedRef,
            isError: true,
          });
          throw err;
        } finally {
          span.end();
        }
      },
    );
  }

  /**
   * Records metrics and emits a `pi-otel`-compatible OpenTelemetry span for a
   * native Pi `mcp__treedb__*` tool call observed via `tool_call` + `tool_result`.
   */
  recordCompletedToolCall(input: CompletedToolCallInput): void {
    const tracer = this.getTracer();
    const estTokens = estimateTokens(input.responseBytes);
    const span = tracer.startSpan(`treedb.mcp.${input.mcpToolName}`, {
      kind: SpanKind.CLIENT,
      startTime: input.startTimeMs,
      attributes: {
        "gen_ai.tool.name": input.piToolName,
        "treedb.mcp.tool": input.mcpToolName,
        "treedb.auto_pinned_ref": input.autoPinnedRef,
        "treedb.codemode_nested": Boolean(input.codemodeNested),
      },
    });
    try {
      span.setAttribute("treedb.latency_ms", Number(input.latencyMs.toFixed(2)));
      span.setAttribute("treedb.response_bytes", input.responseBytes);
      span.setAttribute("treedb.estimated_tokens", estTokens);
      span.setAttribute("treedb.error", input.isError);
      if (input.verifiedCommit) {
        span.setAttribute("treedb.verified_commit", input.verifiedCommit);
      }
      if (input.baseCommit) {
        span.setAttribute("treedb.base_commit", input.baseCommit);
      }
      if (typeof input.overlayFiles === "number") {
        span.setAttribute("treedb.overlay_files", input.overlayFiles);
      }
      if (typeof input.drift === "boolean") {
        span.setAttribute("treedb.drift", input.drift);
      }
      if (typeof input.staleMemories === "number" && input.staleMemories > 0) {
        span.setAttribute("treedb.stale_memories", input.staleMemories);
      }
      span.setStatus({
        code: input.isError ? SpanStatusCode.ERROR : SpanStatusCode.OK,
        ...(input.isError && input.errorMessage ? { message: input.errorMessage } : {}),
      });
    } finally {
      span.end(input.endTimeMs);
    }

    this.record({
      piToolName: input.piToolName,
      mcpToolName: input.mcpToolName,
      latencyMs: input.latencyMs,
      responseBytes: input.responseBytes,
      estimatedTokens: estTokens,
      autoPinnedRef: input.autoPinnedRef,
      codemodeNested: input.codemodeNested,
      verifiedCommit: input.verifiedCommit,
      baseCommit: input.baseCommit,
      overlayFiles: input.overlayFiles,
      drift: input.drift,
      staleMemories: input.staleMemories,
      isError: input.isError,
    });
  }

  record(obs: ToolCallObservation): void {
    this.totalCalls += 1;
    if (obs.isError) this.errorCalls += 1;
    if (obs.verifiedCommit) this.verifiedCommitCalls += 1;
    if ((obs.overlayFiles ?? 0) > 0) this.overlayCalls += 1;
    if ((obs.staleMemories ?? 0) > 0) this.staleMemoryWarnings += obs.staleMemories ?? 0;
    this.totalResponseBytes += obs.responseBytes;
    this.totalEstimatedTokens += obs.estimatedTokens;
    if (this.latencies.length >= 4096) {
      this.latencies.shift();
    }
    this.latencies.push(obs.latencyMs);
    this.byTool.set(obs.piToolName, (this.byTool.get(obs.piToolName) ?? 0) + 1);
  }

  summary(): TelemetrySummary {
    const sorted = [...this.latencies].sort((a, b) => a - b);
    const byToolObj: Record<string, number> = {};
    for (const [k, v] of this.byTool.entries()) {
      byToolObj[k] = v;
    }
    return {
      totalCalls: this.totalCalls,
      errorCalls: this.errorCalls,
      verifiedCommitCalls: this.verifiedCommitCalls,
      overlayCalls: this.overlayCalls,
      staleMemoryWarnings: this.staleMemoryWarnings,
      totalResponseBytes: this.totalResponseBytes,
      totalEstimatedTokens: this.totalEstimatedTokens,
      p50LatencyMs: Number(percentile(sorted, 50).toFixed(2)),
      p95LatencyMs: Number(percentile(sorted, 95).toFixed(2)),
      byTool: byToolObj,
    };
  }

  formatReport(): string {
    const s = this.summary();
    const lines = [
      "TreeDB Session Telemetry (@snissn/pi-treedb)",
      `  Calls: ${s.totalCalls} (${s.errorCalls} errors)`,
      `  Latency: p50=${s.p50LatencyMs} ms, p95=${s.p95LatencyMs} ms`,
      `  Commit-verified calls: ${s.verifiedCommitCalls} (overlay delta used: ${s.overlayCalls})`,
      `  Context payload: ${s.totalResponseBytes} bytes (~${s.totalEstimatedTokens} est. tokens)`,
      `  Stale code-linked memories flagged: ${s.staleMemoryWarnings}`,
    ];
    const tools = Object.entries(s.byTool).sort((a, b) => b[1] - a[1]);
    if (tools.length > 0) {
      lines.push(`  By tool: ${tools.map(([name, count]) => `${name}=${count}`).join(", ")}`);
    }
    return lines.join("\n");
  }
}
