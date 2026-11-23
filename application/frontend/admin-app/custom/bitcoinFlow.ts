import { shortAddress } from './addressDisplay.js';
import { CONSOLE_BASE_URL } from './consoleUrl.js';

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
  status: 'available' | 'unavailable';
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

/** Before an answer, only a Bitcoin record shows its loading or error state; a non-retryable answer (mainnet, another family) shows nothing. */
export function showsFlowPanel(flow: Pick<BitcoinFlow, 'supported' | 'retryable'> | null, pending: boolean, bitcoinHint: boolean): boolean {
  return flow ? flow.supported && flow.retryable !== false : pending && bitcoinHint;
}

function satoshis(value: unknown): bigint | null {
  return typeof value === 'string' && /^\d{1,40}$/.test(value) ? BigInt(value) : null;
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

export function formatSatoshis(value: string | null, unit: 'BTC' | 'sat'): string {
  const amount = satoshis(value);
  if (amount === null) return 'Unavailable';
  const group = (digits: string) => digits.replace(/\B(?=(\d{3})+(?!\d))/g, ',');
  if (unit === 'sat') return group(amount.toString());
  return `${group((amount / 100000000n).toString())}.${(amount % 100000000n).toString().padStart(8, '0')}`;
}

/** An amount as the S screens write it: "0.0012 BTC" with no trailing zeros, or "120,000 sat". */
export function satoshiText(value: string | null, unit: 'BTC' | 'sat'): string {
  const text = formatSatoshis(value, unit);
  if (text === 'Unavailable') return text;
  return unit === 'sat' ? `${text} sat` : `${text.replace(/\.?0+$/, '')} BTC`;
}

export type FlowFact = { label: string; value: string; note: string; muted?: boolean };

/** A payment drawer's Bitcoin rows: each input and output with its address beside it, then the fee; Withheld per side. */
export function flowFacts(flow: BitcoinFlow, cap = 6): FlowFact[] {
  if (flow.status !== 'available') return [{ label: 'Inputs and outputs', value: 'Unavailable', note: '', muted: true }];
  const side = (entries: BitcoinFlowEntry[], visible: boolean, one: string, many: string): FlowFact[] => {
    if (!visible) return [{ label: many, value: 'Withheld', note: '', muted: true }];
    const rows: FlowFact[] = entries.slice(0, cap).map((entry) => ({
      label: one,
      value: entry.coinbase ? 'Coinbase' : satoshiText(entry.value_sats, 'BTC'),
      note: entry.address ? shortAddress(entry.address) : entry.script_type === 'nulldata' ? 'Data' : '',
    }));
    if (entries.length > cap) rows.push({ label: many, value: `${entries.length - cap} more`, note: '', muted: true });
    return rows;
  };
  const coinbase = flow.inputs.some((entry) => entry.coinbase);
  const fee = !flow.inputs_visible || !flow.outputs_visible ? 'Withheld' : coinbase ? 'None' : satoshiText(feeSatoshis(flow.inputs, flow.outputs), 'BTC');
  return [
    ...side(flow.inputs, flow.inputs_visible, 'Input', 'Inputs'),
    ...side(flow.outputs, flow.outputs_visible, 'Output', 'Outputs'),
    { label: 'Network fee', value: fee, note: '', muted: fee === 'Withheld' },
  ];
}

/**
 * A Bitcoin transaction's fee as its page shows it: what the inputs leave over the outputs, only to a viewer of both
 * sides; null when the node gave no answer, so the recorded fee stands.
 */
export function flowFee(flow: BitcoinFlow | null, keys: { from: boolean; to: boolean }, unit: 'BTC' | 'sat'): string | null {
  if (flow?.status !== 'available') return null;
  if (!flow.inputs_visible || !flow.outputs_visible || !keys.from || !keys.to) return 'Withheld';
  const left = feeSatoshis(flow.inputs, flow.outputs);
  return left === null ? null : satoshiText(left, unit);
}

/** The console's read of a transaction's inputs and outputs; a refusal keeps its status for the caller. */
export async function readBitcoinFlow(resourceId: string, recordId: string, signal?: AbortSignal): Promise<BitcoinFlow> {
  const response = await fetch(`${CONSOLE_BASE_URL}/api/transactions/${encodeURIComponent(resourceId)}/${encodeURIComponent(recordId)}/bitcoin-flow`,
    { cache: 'no-store', signal });
  const body = await response.json().catch(() => null);
  if (!response.ok || !body) throw Object.assign(new Error(body?.error || 'Transaction data is unavailable'), { status: response.status });
  return { ...body, inputs: body.inputs ?? [], outputs: body.outputs ?? [] };
}

export function flowPreview(entries: BitcoinFlowEntry[]) {
  const visible = entries.length > 4 ? entries.slice(0, 3) : entries;
  return [
    ...visible.map(entry => ({ entry, count: 1, value_sats: entry.value_sats })),
    ...(entries.length > 4 ? [{ entry: null, count: entries.length - 3, value_sats: totalSatoshis(entries.slice(3)) }] : []),
  ];
}

/** Show text only for push-only OP_RETURN scripts containing valid UTF-8. */
export function opReturnText(hex: string | undefined): string | null {
  if (!hex || hex.length > 32768 || hex.length % 2 || !/^6a(?:[0-9a-f]{2})*$/i.test(hex)) return null;
  const bytes = Uint8Array.from(hex.match(/../g)!, pair => parseInt(pair, 16));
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
      const text = new TextDecoder('utf-8', { fatal: true }).decode(bytes.subarray(offset, offset + size));
      if (/[\u0000-\u0008\u000b\u000c\u000e-\u001f\u007f]/.test(text)) return null;
      parts.push(text);
    } catch { return null; }
    offset += size;
  }
  return parts.join(' ').trim() || null;
}
