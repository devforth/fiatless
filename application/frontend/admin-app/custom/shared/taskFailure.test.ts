import assert from "node:assert/strict";
import test from "node:test";
import { formatConsoleDateTime } from "./consoleDate.js";
import { nodeErrorWords, taskFailure } from "./taskFailure.js";

const TASK = "canonical-evm-live-6e0b6d56-aada-4742-9834-e30fa25e13ce";
const AT = "2026-11-25T19:58:00Z";

// CONSOLE-PLAIN-ERRORS (owner 11-25): what failed, in words, and when; the Go error, its URL and the task id stay behind.
test("a scanner's node error reads as one plain line with its time; the raw text is kept for Details", () => {
  const raw =
    'scan block 9123: Post "https://sepolia.node.example/v3/KEY": context deadline exceeded (Client.Timeout exceeded while awaiting headers)';
  const failure = taskFailure({ task_name: TASK, status: "failed", last_error: raw, last_failure_at: AT });
  assert.equal(failure.line, `Scanner: node too slow, no answer in time · ${formatConsoleDateTime(AT)}`);
  assert.doesNotMatch(failure.line, /https|KEY|6e0b6d56|deadline/);
  assert.equal(failure.raw, `${TASK} · failed · ${raw}`);
});

test("each cause has its words, a database's own error is no node's, and an unknown one is just a failure", () => {
  for (const [text, words] of [
    ["dial tcp 10.0.0.7:8545: connect: connection refused", "Node unreachable."],
    ["read: connection reset by peer", "Node unreachable."],
    ["rpc: 429 Too Many Requests", "The node limits our requests."],
    ["node answered 401 Unauthorized", "The node refused our credentials."],
    ["502 Bad Gateway", "The node is unavailable."],
    ["ERROR: canceling statement due to statement timeout (SQLSTATE 57014)", "A database error."],
  ])
    assert.equal(nodeErrorWords(text), words, text);
  for (const text of ["", "   ", "the decoder refused log 4", null, 42])
    assert.equal(nodeErrorWords(text), null, String(text));
  assert.equal(
    taskFailure({ task_name: "canonical-evm-confirmation-x", status: "failed", last_error: "boom" }).line,
    "Confirmations: failed",
  );
});

test("a stuck task and a silent one say so, and a task of no known kind is a background task", () => {
  assert.equal(
    taskFailure({ task_name: "canonical-evm-watchdog-x", status: "stalled" }).line,
    "Watchdog: stuck past its time limit",
  );
  assert.equal(
    taskFailure({ task_name: TASK, status: "stale", last_success_at: AT }).line,
    `Scanner: not running · last ran ${formatConsoleDateTime(AT)}`,
  );
  assert.equal(taskFailure({ task_name: TASK, status: "stale" }).line, "Scanner: not running");
  assert.equal(
    taskFailure({ task_name: "deposit-sweeper", status: "failed", last_error: "i/o timeout" }).line,
    "A background task: node too slow, no answer in time",
  );
});
