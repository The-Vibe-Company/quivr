// `POST /demo/agent/stream` as an HTTP route: the part of the agent that touches
// `node:http`. The caller (server.mjs) has already authenticated the request and
// passed the same-origin gate; this refuses what the agent cannot take, and streams
// the turn as AI SDK UIMessageStream server-sent events.
import type { IncomingMessage, ServerResponse } from "node:http";
import { pipeUIMessageStreamToResponse } from "ai";
import { readDiag } from "./diag.ts";
import { readAgentConfig, sessionFields, type AgentConfig } from "./config.ts";
import type { AgentSessionFields } from "./contract.ts";
import { AgentHttpError, parseAgentRequest, type ParseDeps } from "./request.ts";
import { runTurn, type RunDeps, type TurnLog } from "./run.ts";
import type { Lookup } from "./verify.ts";

export interface AgentRoute {
  readonly config: AgentConfig;
  readonly enabled: boolean;
  /** Turns running now. */
  readonly active: number;
  sessionFields(): AgentSessionFields;
  /** Answers one request. `ctx` carries what the server knows: the corpora readable now and its predicate validator. */
  stream(req: IncomingMessage, res: ServerResponse, body: unknown, ctx: ParseDeps): Promise<void>;
  /** Refuses new turns, waits for the running ones, and aborts what is left after `timeoutMs`. */
  drain(timeoutMs: number): Promise<void>;
}

export interface AgentOptions {
  env: Record<string, string | undefined>;
  lookup: Lookup;
  seed?: RunDeps["seed"];
  log?: (entry: TurnLog) => void;
  fetch?: typeof fetch;
  /** SSE comment interval while a turn is silent; keeps load balancers from dropping it. */
  keepAliveMs?: number;
  now?: () => number;
  today?: () => string;
}

const KEEP_ALIVE_MS = 15_000;
/** How long a drain waits for turns it has just aborted before it lets the process go. */
const ABORT_GRACE_MS = 2_000;

function refuse(res: ServerResponse, status: number, message: string, headers: Record<string, string> = {}): void {
  if (res.headersSent) {
    res.end();
    return;
  }
  res.writeHead(status, { "Content-Type": "application/json; charset=utf-8", "Cache-Control": "no-store", ...headers });
  res.end(JSON.stringify({ error: message }));
}

export function createResearchAgent(options: AgentOptions): AgentRoute {
  const config = readAgentConfig(options.env);
  // Off unless both QUIVR_AGENT_DIAG_* settings name a file: a local dev-only diagnostic, see diag.ts.
  const diag = readDiag(options.env);
  const running = new Set<AbortController>();
  let draining = false;
  let idle: (() => void) | undefined;
  const settled = (): void => {
    if (!running.size) idle?.();
  };

  return {
    config,
    enabled: config.enabled,
    get active() {
      return running.size;
    },
    sessionFields: () => sessionFields(config),

    async stream(req, res, body, ctx) {
      if (!config.enabled) return refuse(res, 503, "L’agent n’est pas activé.");
      if (draining) return refuse(res, 503, "Le serveur redémarre. Réessayez dans un instant.", { "Retry-After": "5", Connection: "close" });
      let request;
      try {
        request = parseAgentRequest(body, config, ctx);
      } catch (error) {
        if (error instanceof AgentHttpError) return refuse(res, error.status, error.message);
        throw error;
      }
      // A technical guard on simultaneous turns of this instance, not a limit on any user.
      if (running.size >= config.maxConcurrent) return refuse(res, 429, "L’agent est occupé. Réessayez dans un instant.", { "Retry-After": "2" });

      const controller = new AbortController();
      running.add(controller);
      // A browser that goes away stops the model and engine calls behind it.
      res.on("close", () => {
        if (!res.writableFinished) controller.abort();
      });
      req.socket?.setNoDelay?.(true);
      try {
        const stream = runTurn(
          {
            config,
            ...(diag ? { diag } : {}),
            lookup: options.lookup,
            ...(options.seed ? { seed: options.seed } : {}),
            ...(options.log ? { log: options.log } : {}),
            ...(options.fetch ? { fetch: options.fetch } : {}),
            ...(options.now ? { now: options.now } : {}),
            ...(options.today ? { today: options.today } : {}),
          },
          request,
          controller.signal,
        );
        await pipeUIMessageStreamToResponse({
          response: res,
          stream,
          headers: { "Cache-Control": "no-store, no-transform", "X-Accel-Buffering": "no" },
          keepAliveMs: options.keepAliveMs ?? KEEP_ALIVE_MS,
        });
      } finally {
        running.delete(controller);
        settled();
      }
    },

    async drain(timeoutMs) {
      draining = true;
      if (!running.size) return;
      const finished = new Promise<void>((resolve) => {
        idle = resolve;
      });
      let grace: ReturnType<typeof setTimeout> | undefined;
      const timer = setTimeout(() => {
        for (const controller of running) controller.abort();
        // An aborted turn ends at once; one that somehow does not must not hold the shutdown.
        grace = setTimeout(() => idle?.(), ABORT_GRACE_MS);
      }, timeoutMs);
      try {
        await finished;
      } finally {
        clearTimeout(timer);
        clearTimeout(grace);
      }
    },
  };
}
