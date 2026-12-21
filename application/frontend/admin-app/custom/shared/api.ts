// The console's own routes, from the browser: one base under the session cookie's path, never cached, never waiting
// forever, and one refusal. Every page calls them here (consoleRoutes.test.ts keeps fetch out of the rest).
import { CONSOLE_BASE_URL } from "./consoleUrl.js";
import { STEP_UP_REQUIRED, withStepUp } from "./stepUp.js";

export const CONSOLE_API = `${CONSOLE_BASE_URL}/api`;

// A little past the console's own deadline on the backend (src/api/fiatless.ts BACKEND_TIMEOUT_MS), so its 504 arrives
// first.
export const TIMEOUT_MS = 40_000;
// Fail payout, Start over and an arrivals decision: the backend may take two minutes for them.
export const SLOW_TIMEOUT_MS = 130_000;

/** A route's refusal in words: its own sentence, or the backend's code and words (src/api/publicApi.ts refusalOf). */
export function errorMessageOf(body: unknown, status: number): string {
  const error = (body as { error?: unknown } | null)?.error;
  if (typeof error === "string" && error !== "") return error;
  const envelope = error as { code?: unknown; message?: unknown } | null | undefined;
  if (typeof envelope?.message === "string" && envelope.message !== "") {
    return typeof envelope.code === "string" ? `${envelope.message} (${envelope.code})` : envelope.message;
  }
  return `The request failed with status ${status}`;
}

/** Every failed call, in one shape: the status (0 when nothing answered), the backend's code where it named one, its
 *  words as the message, and the body for a page that reads more of it. */
export class ConsoleError extends Error {
  constructor(
    readonly status: number,
    readonly code: string | null,
    message: string,
    readonly body: unknown = null,
  ) {
    super(message);
    this.name = "ConsoleError";
  }
}

/** what: the sentence a code's dialog shows of what the change does, where the change asks for one. */
export type CallOptions = { timeoutMs?: number; signal?: AbortSignal; what?: string };

export type Reply = { ok: boolean; status: number; body: unknown };

/** A route's whole reply, a refusal too, for a page that words each status itself; a ConsoleError when nothing
 *  answered (status 0) or a success's body cannot be read. */
export async function consoleReply(
  method: "GET" | "POST",
  path: `/${string}`,
  body?: unknown,
  options: CallOptions = {},
): Promise<Reply> {
  if (method !== "POST") return replyOnce(method, path, body, options, {});
  // A money change asks for a fresh second-factor code in the two-factor dialog, then goes again with it.
  return withStepUp(
    (headers) => replyOnce(method, path, body, options, headers),
    (reply) => reply.status === 428 && (reply.body as { code?: unknown } | null)?.code === STEP_UP_REQUIRED,
    undefined,
    options.what,
  );
}

async function replyOnce(
  method: "GET" | "POST",
  path: `/${string}`,
  body: unknown,
  options: CallOptions,
  headers: Record<string, string>,
): Promise<Reply> {
  const deadline = AbortSignal.timeout(options.timeoutMs ?? TIMEOUT_MS);
  let response: Response;
  try {
    response = await fetch(`${CONSOLE_API}${path}`, {
      method,
      cache: "no-store",
      headers: method === "POST" ? { "Content-Type": "application/json", ...headers } : undefined,
      body: method === "POST" ? JSON.stringify(body ?? {}) : undefined,
      signal: options.signal ? AbortSignal.any([options.signal, deadline]) : deadline,
    });
  } catch (error: unknown) {
    // The page's own abort stays its own: it knows why it gave up.
    if (options.signal?.aborted) throw error;
    throw new ConsoleError(
      0,
      null,
      deadline.aborted ? "The console did not answer in time." : "The console could not be reached.",
    );
  }
  let answer: unknown = null;
  try {
    answer = await response.json();
  } catch (error: unknown) {
    // Cut mid-body, as before it: a success with no body to read is no answer (a refusal may carry none).
    if (options.signal?.aborted) throw error;
    if (deadline.aborted) throw new ConsoleError(0, null, "The console did not answer in time.");
    if (response.ok) throw new ConsoleError(response.status, null, "The console's answer could not be read.");
  }
  return { ok: response.ok, status: response.status, body: answer };
}

async function call<T>(method: "GET" | "POST", path: `/${string}`, body: unknown, options: CallOptions): Promise<T> {
  const reply = await consoleReply(method, path, body, options);
  if (!reply.ok) {
    const code = (reply.body as { error?: { code?: unknown } } | null)?.error?.code;
    throw new ConsoleError(
      reply.status,
      typeof code === "string" ? code : null,
      errorMessageOf(reply.body, reply.status),
      reply.body,
    );
  }
  return reply.body as T;
}

/** GET a console route: its JSON answer, or a ConsoleError. */
export const consoleGet = <T>(path: `/${string}`, options: CallOptions = {}) =>
  call<T>("GET", path, undefined, options);

/** POST a JSON body to a console route: its JSON answer, or a ConsoleError. */
export const consolePost = <T>(path: `/${string}`, body: unknown = {}, options: CallOptions = {}) =>
  call<T>("POST", path, body, options);
