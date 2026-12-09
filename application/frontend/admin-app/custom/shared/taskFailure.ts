// A worker's or a node's failure in words: what failed, why, and when. The raw text (a task's id, a node's URL, a Go
// error chain, a runbook pointer) stays behind Details: it says more to an engineer and less to anyone else.
import { formatConsoleDateTime } from "./consoleDate.js";

// The most telling cause first: a timeout's text often names the connection it timed out on, and the database's own
// errors (a statement timeout among them) are no node's.
const CAUSES: readonly [RegExp, string][] = [
  [/SQLSTATE [0-9A-Z]{5}|statement timeout/i, "a database error"],
  [/deadline exceeded|time-?out|timed out|awaiting headers/i, "node too slow, no answer in time"],
  [/\b429\b|too many requests|rate.?limit/i, "the node limits our requests"],
  [/\b40[13]\b|unauthori[sz]ed|forbidden|invalid api key/i, "the node refused our credentials"],
  [/\b50[234]\b|bad gateway|service unavailable/i, "the node is unavailable"],
  [
    /connection refused|no such host|network is unreachable|connection reset|broken pipe|\bEOF\b|dial tcp/i,
    "node unreachable",
  ],
];

const causeOf = (text: unknown): string | null =>
  typeof text === "string" ? (CAUSES.find(([pattern]) => pattern.test(text))?.[1] ?? null) : null;

/** What a node's error says, as a sentence; null when the text names none of the causes above. */
export function nodeErrorWords(text: unknown): string | null {
  const cause = causeOf(text);
  return cause === null ? null : `${cause[0].toUpperCase()}${cause.slice(1)}.`;
}

// task_health's own names (internal/tasks): the network page lists its network's canonical-<family>-<kind>-<id> tasks.
const KINDS: readonly [RegExp, string][] = [
  [/-live-/, "Scanner"],
  [/-confirmation-/, "Confirmations"],
  [/-watchdog-/, "Watchdog"],
];

/** A task_health row as GET /admin/api/networks/status lists it (src/api/networks.ts LANES_SQL). */
export type TaskLane = {
  task_name?: unknown;
  status?: unknown;
  last_error?: unknown;
  last_failure_at?: unknown;
  last_success_at?: unknown;
};

/** One plain line for a failing or silent task ("Scanner: node too slow, no answer in time · <when>"), and the row's own
 *  text for Details. */
export function taskFailure(lane: TaskLane): { line: string; raw: string } {
  const name = typeof lane.task_name === "string" ? lane.task_name : "";
  const kind = KINDS.find(([pattern]) => pattern.test(name))?.[1] ?? "A background task";
  const error = typeof lane.last_error === "string" ? lane.last_error : "";
  const when = (value: unknown) => (formatConsoleDateTime(value) ? ` · ${formatConsoleDateTime(value)}` : "");
  const line =
    lane.status === "stalled"
      ? `${kind}: stuck past its time limit`
      : lane.status === "stale"
        ? `${kind}: not running${when(lane.last_success_at).replace(" · ", " · last ran ")}`
        : `${kind}: ${causeOf(error) ?? "failed"}${when(lane.last_failure_at)}`;
  return { line, raw: [name, typeof lane.status === "string" ? lane.status : "", error].filter(Boolean).join(" · ") };
}
