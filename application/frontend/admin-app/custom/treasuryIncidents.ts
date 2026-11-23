// Treasury incidents: what each kind is called on every screen, and the acknowledge call.
import { formatAssetAmount } from "./exactDecimal.js";

export const ACKNOWLEDGE_KEY = "custom:treasury_incidents.acknowledge";

/** A row of GET /admin/api/treasury-incidents. */
export type Incident = {
  id: string;
  chain_name: string | null;
  network: string | null;
  wallet_id: string;
  chain_asset_id: string;
  chain_transaction_id: string;
  tx_hash: string | null;
  symbol: string | null;
  amount: string;
  kind: string;
  detected_at: string;
};

// The amount is the treasury's signed movement in the asset. A spend from outside is "Spent outside Fiatless", the
// name a deposit address's outside spend shares; every other kind keeps its own sentence.
export function incidentLine(incident: Pick<Incident, "kind" | "amount" | "symbol">): { what: string; amount: string } {
  const shown = formatAssetAmount(incident.amount);
  const size = (signed: boolean) =>
    `${signed ? shown.text : shown.text.replace(/^-/, "")}${shown.truncated ? "…" : ""}${incident.symbol ? ` ${incident.symbol}` : ""}`;
  if (incident.kind === "outside_outflow") {
    return shown.text.startsWith("-")
      ? { what: "Spent outside Fiatless", amount: size(false) }
      : { what: "Treasury moved outside Fiatless", amount: `+${size(false)}` };
  }
  if (incident.kind === "reserved_input_spent") return { what: "A payout's reserved coin was spent outside Fiatless", amount: size(true) };
  return { what: `Treasury incident: ${incident.kind.replace(/_/g, " ")}`, amount: size(true) };
}

// The incident leaves the list only when the backend says it is closed; a refusal is the backend's own words.
export async function acknowledgeIncident(id: string, reason: string): Promise<void> {
  const response = await fetch(`/admin/api/treasury-incidents/${encodeURIComponent(id)}/acknowledge`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ reason }),
    cache: "no-store",
    signal: AbortSignal.timeout(30000),
  });
  if (response.ok) return;
  const body: unknown = await response.json().catch(() => null);
  const stated = (body as { error?: unknown } | null)?.error;
  throw new Error(typeof stated === "string" && stated !== "" ? stated : `The request failed (${response.status}).`);
}
