import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { parse } from "yaml";

import { FUNDING_REASONS } from "./chainStatus.js";
import { latestRows } from "../shared/homeBalances.js";
import { NOT_SETTLED } from "../shared/treasuryCount.js";
import { PAYOUT_FAILURE_CODES, PAYOUT_WAITING_REASONS, withdrawalView } from "../shared/withdrawalState.js";

const spec = (name: string) => parse(readFileSync(new URL(`../../../../backend/api/${name}`, import.meta.url), "utf8"));
const merchant = spec("fiatless-v1.yaml").components.schemas;
const operator = spec("fiatless-operator.yaml").components.schemas;

// Each code enum the API answers and the console words: every code has its words, none reads as the raw code.
const WALKS: { enum: string; codes: unknown[]; worded: readonly string[] }[] = [
  { enum: "PayoutFailureCode", codes: merchant.PayoutFailureCode.enum, worded: PAYOUT_FAILURE_CODES },
  { enum: "PayoutWaitingReason", codes: merchant.PayoutWaitingReason.enum, worded: PAYOUT_WAITING_REASONS },
  { enum: "NotSettledReason", codes: operator.NotSettledReason.enum, worded: Object.keys(NOT_SETTLED) },
  {
    enum: "TreasuryFunding.reason",
    codes: operator.TreasuryFunding.properties.reason.oneOf[0].enum,
    worded: FUNDING_REASONS,
  },
];

test("every code an API enum answers has the console's words", () => {
  for (const walk of WALKS) {
    const codes = walk.codes.filter((code): code is string => typeof code === "string");
    assert.ok(codes.length >= 6, `read ${codes.length} codes of ${walk.enum}`);
    for (const code of codes)
      assert.ok(walk.worded.includes(code), `${walk.enum} answers ${code}, which the console does not word`);
  }
});

test("a failed payout reads its cause in words, never its code", () => {
  for (const failure_code of merchant.PayoutFailureCode.enum as string[]) {
    const view = withdrawalView({ status: "failed", failure_code });
    assert.ok(view.reason && !view.reason.includes(failure_code) && !view.why.includes("No description"), failure_code);
  }
});

test("a payout on Home's Latest reads its status in words, never the stored one", () => {
  // Only the API answers reorged: the payouts table, which Home reads, cannot hold it.
  const statuses = (merchant.PayoutStatus.enum as string[]).filter((status) => status !== "reorged");
  assert.ok(statuses.length >= 7, `read ${statuses.length} payout statuses`);
  for (const state of statuses) {
    const [row] = latestRows(
      [
        {
          kind: "payout",
          item: {
            id: "w",
            network_id: "n",
            chain_name: "Tron",
            network: "NILE",
            symbol: "TRX",
            amount: "1",
            state,
            at: "2026-12-03T10:00:00Z",
          },
        },
      ],
      Date.parse("2026-12-03T11:00:00Z"),
    );
    assert.notEqual(row.word, state);
  }
});
