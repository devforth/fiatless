// The one piece of judgement on the overview page: given what the chain says a
// treasury holds and what the ledger says is owned, decide what may be
// printed and how loudly.
//
// The two are NOT the same population and this file exists so that nothing on
// the page ever pretends they are. The ledger counts unswept deposit float plus
// swept treasury money; the treasury address counts only what has been swept.
// So the honest relation is one-sided:
//
//     ledger.confirmed >= treasury.confirmed
//
// A ledger that runs HIGHER is ordinary and is never an alarm — that gap is
// money still sitting in deposit wallets, which the page names separately. A
// treasury that runs higher means coins are at the treasury that nothing
// owns in the ledger, which is a real defect observed on this system: 137,497
// satoshi on chain against a ledger balance of exactly 0, because ownership is
// attributed by sweep link and no link existed. A page that had averaged those
// two numbers, or preferred the larger, would have reported a healthy balance
// through the whole incident.
//
// Everything here is exact-decimal strings end to end. No balance passes
// through a JavaScript Number, not even to compare two of them.

import {
  addExactDecimals,
  canonicalExactDecimal,
  isPositiveExactDecimal,
  multiplyExactDecimals,
  formatAssetAmount,
  USD_DECIMALS,
} from "./exactDecimal.js";
import { referenceState, type Rate } from "./rates.js";

/** What the chain says, read from wallet_asset_balances at the treasury address. */
export type TreasuryRow = {
  /** Exact decimal string. Null when the view produced no row for this asset. */
  confirmedAmount: string | null;
  /** False while the treasury's own history walk is unfinished. */
  historyComplete: boolean | null;
  /** Surfaced verbatim when the walk is unfinished, so the operator can act. */
  historySyncStatus: string | null;
};

/**
 * What the ledger says. `error` carries the reason the call failed; an errored
 * source is UNKNOWN and must never be rendered as agreement or as zero.
 */
export type LedgerRow = { confirmed: string; held?: string; available?: string; spendable?: boolean } | { error: string };

export type ReconcileInput = {
  /** Null when wallet_meta names a treasury no derived wallet matches. */
  treasury: TreasuryRow | null;
  /** Null when this asset was not asked for at all. */
  ledger: LedgerRow | null;
};

export type Reconciliation = {
  /** The amount to print, or null when nothing may be printed. */
  headline: string | null;
  /** True when the headline must drop out of hero weight and carry its reason. */
  demoted: boolean;
  /** Coins at the treasury the ledger does not own. Exact decimal string, or null. */
  shortfall: string | null;
  /** True when no amount at all may appear for this asset. */
  withheld: boolean;
  /** One line saying why, shown beside the figure. Null when there is nothing to say. */
  reason: string | null;
  /** False when the two sides were not compared, for any reason. */
  compared: boolean;
};

const WITHHELD: Omit<Reconciliation, "reason"> = {
  headline: null,
  demoted: false,
  shortfall: null,
  withheld: true,
  compared: false,
};

/**
 * `a - b`, exactly, built from the primitives that already exist rather than a
 * new one: multiplying by -1 negates without rounding and addExactDecimals
 * aligns the scales.
 */
function subtract(a: unknown, b: unknown): string {
  return addExactDecimals(a, multiplyExactDecimals(b, "-1"));
}

export function reconcile(input: ReconcileInput): Reconciliation {
  const { treasury, ledger } = input;

  // No row at all means wallet_meta.main_wallet matched no derived wallet: an
  // address spelling drift between the custody root and the wallets table.
  // Falling through to zero here would report an empty treasury for a full one,
  // which is the worst wrong answer this page can give.
  if (treasury === null) {
    return { ...WITHHELD, reason: "Treasury address not resolved — figures withheld" };
  }

  // A partial history sums a fragment of the truth and looks like a balance. A
  // treasury walked 138 of its 538 transactions once reported 32,000 TRX ABOVE
  // the chain, so the fragment is refused before anything else — before the
  // comparison, before the rate, and before the zero shortcut.
  if (treasury.historyComplete === false) {
    const status = treasury.historySyncStatus ?? "unknown";
    // The status word is raw column data and reads benignly on its own —
    // 'pending' sounds like "any moment now" for a state in which six sweep
    // queries skip this chain forever. The sentence names the consequence, so
    // the operator does not have to know what the column means.
    return {
      ...WITHHELD,
      reason:
        `Partial — treasury history sync is '${status}', so balances are withheld and ` +
        "this chain will not sweep. Run: fiatless history-resume",
    };
  }

  // A NULL amount is not zero. It means the view produced no effects for this
  // asset yet, which the page says in words; a printed 0 would claim effects
  // exist and net out.
  if (treasury.confirmedAmount === null) {
    return { ...WITHHELD, reason: "Nothing seen yet at the treasury" };
  }

  const headline = canonicalExactDecimal(treasury.confirmedAmount);

  // The chain figure stands on its own. Everything below decides only whether
  // it may be trusted at hero weight, so a missing or incomparable ledger
  // degrades the presentation and never the number.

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
    // ledger >= treasury: the invariant holds. The remainder is unswept deposit
    // float, which the page names in its own section. Nothing to say here, and
    // deliberately no tick: silence is the only honest way to report a check
    // that passed, because a green mark reads the same whether the comparison
    // ran or was skipped.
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

/**
 * The unattributed share, as a phrase to print AFTER the amount.
 *
 * Integer arithmetic on the exact decimals, scaled to eighteen places, so the
 * phrase cannot disagree with the figures beside it. A share that rounds below
 * 0.1% returns "" rather than "0%": on a ten-billion-token treasury a rounded
 * zero would sit beside a shortfall of millions.
 */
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
