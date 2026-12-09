import { shortAddress } from "./addressDisplay.js";
import { ConsoleError, consoleGet } from "./api.js";

/** Amounts are integer satoshi strings. */
export type BitcoinFlowEntry = {
  index: number;
  value_sats: string | null;
  address?: string | null;
  txid?: string;
  vout?: number;
  coinbase?: boolean;
  script_type?: string;
  script_hex?: string;
};

export type BitcoinFlow = {
  supported: boolean;
  status: "available" | "unavailable";
  reason?: string;
  retryable?: boolean;
  tx_hash?: string;
  blockchain_id?: string;
  network?: string;
  explorer_url?: string;
  source?: string;
  observed_at?: string;
  inputs_visible: boolean;
  outputs_visible: boolean;
  inputs: BitcoinFlowEntry[];
  outputs: BitcoinFlowEntry[];
};

/** Before an answer, only a Bitcoin record shows its loading or error state; a non-retryable answer (another family) shows nothing. */
export function showsFlowPanel(
  flow: Pick<BitcoinFlow, "supported" | "retryable"> | null,
  pending: boolean,
  bitcoinHint: boolean,
): boolean {
  return flow ? flow.supported && flow.retryable !== false : pending && bitcoinHint;
}

function satoshis(value: unknown): bigint | null {
  return typeof value === "string" && /^\d{1,40}$/.test(value) ? BigInt(value) : null;
}

/** Missing prevouts and coinbase issuance cannot be summed as spent inputs. */
export function totalSatoshis(entries: BitcoinFlowEntry[]): string | null {
  if (!entries.length) return null;
  let total = 0n;
  for (const entry of entries) {
    const value = satoshis(entry.value_sats);
    if (entry.coinbase || value === null) return null;
    total += value;
  }
  return total.toString();
}

export function feeSatoshis(inputs: BitcoinFlowEntry[], outputs: BitcoinFlowEntry[]): string | null {
  const input = totalSatoshis(inputs);
  const output = totalSatoshis(outputs);
  if (input === null || output === null) return null;
  const fee = BigInt(input) - BigInt(output);
  return fee < 0n ? null : fee.toString();
}

export function formatSatoshis(value: string | null, unit: "BTC" | "sat"): string {
  const amount = satoshis(value);
  if (amount === null) return "Unavailable";
  const group = (digits: string) => digits.replace(/\B(?=(\d{3})+(?!\d))/g, ",");
  if (unit === "sat") return group(amount.toString());
  return `${group((amount / 100000000n).toString())}.${(amount % 100000000n).toString().padStart(8, "0")}`;
}

/** An amount as the S screens write it: "0.0012 BTC" with no trailing zeros, or "120,000 sat". */
export function satoshiText(value: string | null, unit: "BTC" | "sat"): string {
  const text = formatSatoshis(value, unit);
  if (text === "Unavailable") return text;
  return unit === "sat" ? `${text} sat` : `${text.replace(/\.?0+$/, "")} BTC`;
}

export type FlowFact = { label: string; value: string; note: string; muted?: boolean };

/** A payment drawer's Bitcoin rows: each input and output with its address beside it, then the fee; Withheld per side. */
export function flowFacts(flow: BitcoinFlow, cap = 6): FlowFact[] {
  if (flow.status !== "available")
    return [{ label: "Inputs and outputs", value: "Unavailable", note: "", muted: true }];
  const side = (entries: BitcoinFlowEntry[], visible: boolean, one: string, many: string): FlowFact[] => {
    if (!visible) return [{ label: many, value: "Withheld", note: "", muted: true }];
    const rows: FlowFact[] = entries.slice(0, cap).map((entry) => ({
      label: one,
      value: entry.coinbase ? "Coinbase" : satoshiText(entry.value_sats, "BTC"),
      note: entry.address ? shortAddress(entry.address) : entry.script_type === "nulldata" ? "Data" : "",
    }));
    if (entries.length > cap) rows.push({ label: many, value: `${entries.length - cap} more`, note: "", muted: true });
    return rows;
  };
  const coinbase = flow.inputs.some((entry) => entry.coinbase);
  const fee =
    !flow.inputs_visible || !flow.outputs_visible
      ? "Withheld"
      : coinbase
        ? "None"
        : satoshiText(feeSatoshis(flow.inputs, flow.outputs), "BTC");
  return [
    ...side(flow.inputs, flow.inputs_visible, "Input", "Inputs"),
    ...side(flow.outputs, flow.outputs_visible, "Output", "Outputs"),
    { label: "Network fee", value: fee, note: "", muted: fee === "Withheld" },
  ];
}

/**
 * A Bitcoin transaction's fee as its page shows it: what the inputs leave over the outputs, only to a viewer of both
 * sides; null when the node gave no answer, so the recorded fee stands.
 */
export function flowFee(
  flow: BitcoinFlow | null,
  keys: { from: boolean; to: boolean },
  unit: "BTC" | "sat",
): string | null {
  if (flow?.status !== "available") return null;
  if (!flow.inputs_visible || !flow.outputs_visible || !keys.from || !keys.to) return "Withheld";
  const left = feeSatoshis(flow.inputs, flow.outputs);
  return left === null ? null : satoshiText(left, unit);
}

export type FlowRows = { shown: BitcoinFlowEntry[]; rest: { count: number; sats: string | null; ours: number } | null };

/**
 * The rows a side's list shows: all of them while the side is open or holds at most `cap`; else `cap - 1`, ours kept in
 * their place, and one "+N more" row with the others' sum (null when one of them has no value) and how many are ours.
 */
export function flowRows(
  entries: BitcoinFlowEntry[],
  cap: number,
  all: boolean,
  ours: (entry: BitcoinFlowEntry) => boolean,
): FlowRows {
  if (all || entries.length <= cap) return { shown: entries, rest: null };
  const pinned = entries.filter(ours).slice(0, cap - 1);
  let room = cap - 1 - pinned.length;
  const shown = entries.filter((entry) => pinned.includes(entry) || room-- > 0);
  const others = entries.filter((entry) => !shown.includes(entry));
  return { shown, rest: { count: others.length, sats: totalSatoshis(others), ours: others.filter(ours).length } };
}

/** A list row's height: each ribbon ends on its row's centre. */
export const RIBBON_ROW = 44;
// The larger side's total, a value's floor, a zero value's hairline, an unknown value's band, the room the fee hangs in,
// and the most rows a side may show and still be drawn: past it the bands run near-vertical to a far hub.
const BAND = 32,
  THIN = 2,
  HAIR = 1,
  GHOST = 8,
  FEE_ROOM = 40,
  MOST_ROWS = 12;

export type Ribbon = { d: string; tone: "ours" | "other" | "unknown"; width: number };
export type FlowRibbons = { height: number; ribbons: Ribbon[]; hub: [number, number]; fee: number | null };

/**
 * Bands from the inputs' rows (x 0) and the outputs' (x 100) into one hub at x 50; y is in px. Each band takes its
 * value's true share of the hub on one scale, so the part no output takes is the fee; it is drawn at least THIN thick,
 * centred on its share. An unknown value (a missing prevout, the block reward, a "+N more" holding one) is a ghost band
 * of no scale. A "+N more" band is ours when every row it folds is.
 */
export function flowRibbons(
  inputs: FlowRows,
  outputs: FlowRows,
  ours: (entry: BitcoinFlowEntry) => boolean,
  fee: string | null,
): FlowRibbons | null {
  const ends = (rows: FlowRows) => [
    ...rows.shown.map((entry) => ({ value: entry.coinbase ? null : satoshis(entry.value_sats), ours: ours(entry) })),
    ...(rows.rest ? [{ value: satoshis(rows.rest.sats), ours: rows.rest.ours === rows.rest.count }] : []),
  ];
  const sides = [ends(inputs), ends(outputs)];
  if (!sides[0].length || !sides[1].length || sides.some((side) => side.length > MOST_ROWS)) return null;
  const [left, right] = sides.map((side) => side.reduce((total, end) => total + (end.value ?? 0n), 0n));
  const scale = Number(left > right ? left : right);
  const share = (value: bigint | null) => (value === null ? GHOST : value === 0n ? 0 : (Number(value) / scale) * BAND);
  const width = (value: bigint | null) => (value === null ? GHOST : value === 0n ? HAIR : Math.max(THIN, share(value)));
  const span = Math.max(...sides.map((side) => side.reduce((total, end) => total + share(end.value), 0)));
  const due = satoshis(fee);
  const room = due !== null && due > 0n ? FEE_ROOM : 2;
  const rows = Math.max(sides[0].length, sides[1].length) * RIBBON_ROW;
  // Between the two sides' middles, inside the drawing, the fee's room below it.
  const top = Math.max(
    2,
    Math.min(((sides[0].length + sides[1].length) * RIBBON_ROW) / 4 - span / 2, rows - span - room),
  );
  const ribbons = sides.flatMap((side, index) => {
    let at = top;
    return side.map((end, row) => {
      const part = share(end.value);
      const d = link(index ? 100 : 0, row * RIBBON_ROW + RIBBON_ROW / 2, at + part / 2);
      at += part;
      return {
        d,
        tone: end.value === null ? ("unknown" as const) : end.ours ? ("ours" as const) : ("other" as const),
        width: width(end.value),
      };
    });
  });
  return {
    height: Math.ceil(Math.max(rows, top + span + room)),
    ribbons,
    hub: [top, top + span],
    fee: room === FEE_ROOM ? top + span : null,
  };
}

// A band's centre line from its row (x0, y0) to the hub (50, y1), level at both ends. It is drawn as a stroke its width
// thick, so a steep band keeps its thickness along the run.
function link(x0: number, y0: number, y1: number): string {
  const r = (n: number) => Math.round(n * 100) / 100;
  const m = (x0 + 50) / 2;
  return `M${x0} ${r(y0)}C${m} ${r(y0)} ${m} ${r(y1)} 50 ${r(y1)}`;
}

/** The console's read of a transaction's inputs and outputs; a refusal (a ConsoleError) keeps its status for the caller. */
export async function readBitcoinFlow(
  resourceId: string,
  recordId: string,
  signal?: AbortSignal,
): Promise<BitcoinFlow> {
  const body = await consoleGet<BitcoinFlow | null>(
    `/transactions/${encodeURIComponent(resourceId)}/${encodeURIComponent(recordId)}/bitcoin-flow`,
    { signal },
  );
  if (!body) throw new ConsoleError(502, null, "Transaction data is unavailable");
  return { ...body, inputs: body.inputs ?? [], outputs: body.outputs ?? [] };
}

/** Show text only for push-only OP_RETURN scripts containing valid UTF-8. */
export function opReturnText(hex: string | undefined): string | null {
  if (!hex || hex.length > 32768 || hex.length % 2 || !/^6a(?:[0-9a-f]{2})*$/i.test(hex)) return null;
  const bytes = Uint8Array.from(hex.match(/../g)!, (pair) => parseInt(pair, 16));
  const parts: string[] = [];
  let offset = 1;
  while (offset < bytes.length) {
    let size = bytes[offset++];
    if (size >= 76 && size <= 78) {
      const lengthBytes = 2 ** (size - 76);
      if (offset + lengthBytes > bytes.length) return null;
      size = 0;
      for (let i = 0; i < lengthBytes; i++) size += bytes[offset++] * 2 ** (i * 8);
    } else if (size > 75) return null;
    if (offset + size > bytes.length) return null;
    try {
      const text = new TextDecoder("utf-8", { fatal: true }).decode(bytes.subarray(offset, offset + size));
      // eslint-disable-next-line no-control-regex -- a control character in a memo is the refusal
      if (/[\u0000-\u0008\u000b\u000c\u000e-\u001f\u007f]/.test(text)) return null;
      parts.push(text);
    } catch {
      return null;
    }
    offset += size;
  }
  return parts.join(" ").trim() || null;
}
