// Invariant: ledger.confirmed >= treasury.confirmed (the ledger also counts unswept deposit float).
// A treasury above its ledger is a real defect and is never averaged away. Amounts stay exact-decimal strings.

import {
  addExactDecimals,
  canonicalExactDecimal,
  isPositiveExactDecimal,
  multiplyExactDecimals,
  formatAssetAmount,
  USD_DECIMALS,
} from "./exactDecimal.js";
import { referenceState, type Rate } from "./rates.js";

export type TreasuryRow = {
  confirmedAmount: string | null;
  historyComplete: boolean | null;
  historySyncStatus: string | null;
};

/** An errored ledger is unknown: never render it as agreement or as zero. */
export type LedgerRow = { confirmed: string; held?: string; available?: string; spendable?: boolean } | { error: string };

export type ReconcileInput = {
  treasury: TreasuryRow | null;
  ledger: LedgerRow | null;
};

export type Reconciliation = {
  headline: string | null;
  demoted: boolean;
  shortfall: string | null;
  withheld: boolean;
  reason: string | null;
  compared: boolean;
};

const WITHHELD: Omit<Reconciliation, "reason"> = {
  headline: null,
  demoted: false,
  shortfall: null,
  withheld: true,
  compared: false,
};

function subtract(a: unknown, b: unknown): string {
  return addExactDecimals(a, multiplyExactDecimals(b, "-1"));
}

export function reconcile(input: ReconcileInput): Reconciliation {
  const { treasury, ledger } = input;

  // Never fall through to zero: a missing row means the treasury address did not resolve.
  if (treasury === null) {
    return { ...WITHHELD, reason: "Treasury address not resolved — figures withheld" };
  }

  // A partial history is refused first: its fragment sum looks like a balance.
  if (treasury.historyComplete === false) {
    const status = treasury.historySyncStatus ?? "unknown";
    return {
      ...WITHHELD,
      reason:
        `Partial — treasury history sync is '${status}', so balances are withheld and ` +
        "this chain will not sweep. Run: fiatless history-resume",
    };
  }

  // NULL is not zero: no effects seen yet.
  if (treasury.confirmedAmount === null) {
    return { ...WITHHELD, reason: "Nothing seen yet at the treasury" };
  }

  const headline = canonicalExactDecimal(treasury.confirmedAmount);

  // From here the chain figure stands; a missing or failed ledger only demotes it.

  if (ledger === null) {
    return {
      headline,
      demoted: true,
      shortfall: null,
      withheld: false,
      compared: false,
      reason: "Ledger not read — not compared",
    };
  }

  if ("error" in ledger) {
    return {
      headline,
      demoted: true,
      shortfall: null,
      withheld: false,
      compared: false,
      reason: `Ledger: could not compare (${ledger.error})`,
    };
  }

  const excess = subtract(headline, ledger.confirmed);
  if (!isPositiveExactDecimal(excess)) {
    // Invariant holds. Deliberately no tick: it would look the same if the check had been skipped.
    return {
      headline,
      demoted: false,
      shortfall: null,
      withheld: false,
      compared: true,
      reason: null,
    };
  }

  return {
    headline,
    demoted: true,
    shortfall: excess,
    withheld: false,
    compared: true,
    reason:
      "Coins at the treasury address the ledger does not own — an effect with no " +
      "sweep link is never posted. No console or CLI action repairs this.",
  };
}

// BigInt on the exact decimals, so the phrase cannot disagree with the figures beside it.
export function unattributedShare(treasury: string, shortfall: string): string {
  try {
    const scale = (v: string) => {
      const [whole, frac = ""] = v.split(".");
      return BigInt(whole + frac.padEnd(18, "0").slice(0, 18));
    };
    const total = scale(treasury);
    if (total <= 0n) return "";
    const missing = scale(shortfall);
    if (missing <= 0n) return "";
    const tenths = Number((missing * 1000n) / total);
    if (tenths < 1) return "<0.1%";
    if (tenths >= 1000) return "100%";
    return `${(tenths / 10).toFixed(1)}%`;
  } catch {
    return "";
  }
}

/** The configured explorer's address page, preserving its network path/query. */
export function treasuryExplorerUrl(template: unknown, address: unknown, chain: unknown): string | null {
  if (typeof template !== "string" || typeof address !== "string" || !address) return null;
  const paths: Record<string, [string, string]> = {
    bitcoin: ["/tx/", "/address/"], ethereum: ["/tx/", "/address/"],
    bsc: ["/tx/", "/address/"], tron: ["/transaction/", "/address/"],
    solana: ["/tx/", "/account/"], xrpl: ["/transactions/", "/accounts/"],
  };
  const path = paths[String(chain)] ?? (String(chain).startsWith("evm-") ? paths.ethereum : null);
  if (!path || !template.includes(`${path[0]}{{tx_id}}`)) return null;
  try {
    const url = new URL(template.replace(`${path[0]}{{tx_id}}`, `${path[1]}${encodeURIComponent(address)}`));
    return url.protocol === "https:" && !url.username && !url.password ? url.href : null;
  } catch {
    return null;
  }
}

/** A secondary approximation always names the evidence behind its price. */
export function overviewUsd(amount: string, rate: Rate | undefined, now: number): string {
  if (!rate) return "unvalued · no USD reference";
  const evidence = referenceState(rate, now);
  if (!rate.price || !isPositiveExactDecimal(rate.price) || ["disputed", "unavailable"].includes(evidence.status)) {
    return `unvalued · rate ${evidence.status}`;
  }
  const value = formatAssetAmount(multiplyExactDecimals(amount, rate.price), USD_DECIMALS);
  return `≈ $${value.text} · rate ${evidence.status}${evidence.eligible ? "" : ", not eligible"}`;
}
