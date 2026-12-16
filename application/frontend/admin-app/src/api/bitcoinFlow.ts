import express from "express";
import AdminForth, { Filters } from "adminforth";
import type { AdminRuntimeMode } from "../runtimeAdmission.js";
import { fieldKey, resourceKey, sessionCan } from "../permissions.js";
import { foreignKeyOf } from "../../custom/shared/addressDisplay.js";
import type { BitcoinFlowEntry } from "../../custom/shared/bitcoinFlow.js";
import { explorerTxUrl } from "../../custom/shared/explorerLink.js";
import { inModeBlockchainIds } from "../../custom/shared/networkMode.js";
import { callFiatless, isUuid } from "./fiatless.js";
import { refused, route } from "./route.js";
import { reasonOf } from "../logSafe.js";

const RESOURCES = ["wallet_transactions", "payments", "chain_transactions"] as const;
type TransactionResource = (typeof RESOURCES)[number];

// The field grant that reveals each side; a payment's receiving side is its deposit address.
const SIDE_FIELDS: Record<TransactionResource, { inputs: string; outputs: string }> = {
  wallet_transactions: { inputs: "sender_address", outputs: "recipient_address" },
  payments: { inputs: "sender_address", outputs: "deposit_address" },
  chain_transactions: { inputs: "sender_address", outputs: "recipient_address" },
};

function recordIdValid(resource: TransactionResource, id: string): boolean {
  if (resource === "chain_transactions") return isUuid(id);
  const parts = id.split(":");
  return parts.length === 3 && parts.every(isUuid);
}

// As Core spells a txid, and the backend stores it.
function bitcoinHash(value: unknown): string | null {
  return typeof value === "string" && /^[0-9a-f]{64}$/.test(value) ? value : null;
}

/** Only contract fields leave the proxy, including on a visible side. */
function entriesOf(value: unknown): BitcoinFlowEntry[] | null {
  if (!Array.isArray(value)) return null;
  const entries: BitcoinFlowEntry[] = [];
  for (const row of value) {
    if (!row || typeof row !== "object" || !Number.isSafeInteger(row.index) || row.index < 0) return null;
    if (row.value_sats !== null && (typeof row.value_sats !== "string" || !/^\d{1,40}$/.test(row.value_sats)))
      return null;
    entries.push({
      index: row.index,
      value_sats: row.value_sats,
      ...(typeof row.address === "string" ? { address: row.address } : {}),
      ...(typeof row.txid === "string" ? { txid: row.txid } : {}),
      ...(Number.isSafeInteger(row.vout) && row.vout >= 0 ? { vout: row.vout } : {}),
      ...(typeof row.coinbase === "boolean" ? { coinbase: row.coinbase } : {}),
      ...(typeof row.script_type === "string" ? { script_type: row.script_type } : {}),
      ...(typeof row.script_hex === "string" ? { script_hex: row.script_hex } : {}),
    });
  }
  return entries;
}

export function initBitcoinFlowApi(
  app: express.Application,
  admin: AdminForth,
  mode: AdminRuntimeMode,
  client: typeof callFiatless = callFiatless,
) {
  // Each record answers to its own resource's show key; any of the three passes the route's gate.
  route(app, admin, {
    method: "get",
    path: "/transactions/:resourceId/:recordId/bitcoin-flow",
    key: RESOURCES.map((name) => resourceKey(name, "show")),
    parse: (req) => {
      const resource = String(req.params.resourceId ?? "") as TransactionResource;
      if (!RESOURCES.includes(resource)) return refused("Unsupported transaction resource");
      const permission = resourceKey(resource, "show");
      if (!sessionCan(req.adminUser, permission)) return refused(`Your role does not hold ${permission}`, 403);
      const recordId = String(req.params.recordId ?? "");
      if (!recordIdValid(resource, recordId)) return refused("Not a transaction record id");
      if (mode !== "testnet" && mode !== "mainnet") return refused("Console network mode is unavailable", 503);
      return { ok: true, value: { resource, recordId } };
    },
    handle: async ({ req, res, value: { resource, recordId } }) => {
      try {
        // admin.resource().get skips the resource's show hooks, so the network fence is enforced here.
        const record = await admin.resource(resource).get([Filters.EQ("id", recordId)]);
        const blockchainId = foreignKeyOf(record, "blockchain_id");
        const canonicalId =
          resource === "chain_transactions" ? record?.id : foreignKeyOf(record, "chain_transaction_id");
        if (!record || !isUuid(blockchainId) || !isUuid(canonicalId)) {
          res.status(404).json({ error: "Transaction not found" });
          return;
        }
        const chain = await admin.resource("blockchains").get([Filters.EQ("id", blockchainId)]);
        if (!chain || !inModeBlockchainIds(mode, [chain]).includes(blockchainId)) {
          res.status(404).json({ error: "Transaction not found" });
          return;
        }
        const familyId = foreignKeyOf(chain, "chain_id");
        const family = familyId ? await admin.resource("chains").get([Filters.EQ("id", familyId)]) : null;
        if (!family) {
          res.status(503).json({ error: "Transaction chain metadata is unavailable" });
          return;
        }
        const base = {
          supported: family.code === "bitcoin",
          tx_hash: record.tx_hash,
          blockchain_id: blockchainId,
          network: chain.network,
          ...(family.code === "bitcoin" && explorerTxUrl(chain.explorer_url, record.tx_hash)
            ? { explorer_url: chain.explorer_url }
            : {}),
          inputs_visible: sessionCan(req.adminUser, fieldKey(resource, SIDE_FIELDS[resource].inputs)),
          outputs_visible: sessionCan(req.adminUser, fieldKey(resource, SIDE_FIELDS[resource].outputs)),
          inputs: [] as BitcoinFlowEntry[],
          outputs: [] as BitcoinFlowEntry[],
        };
        if (!base.supported) {
          res.json({
            ...base,
            status: "unavailable",
            retryable: false,
            reason: "Input and output evidence applies to Bitcoin transactions only.",
          });
          return;
        }
        const expectedHash = bitcoinHash(record.tx_hash);
        if (!expectedHash) {
          res.status(503).json({ error: "Transaction hash is unavailable" });
          return;
        }
        const upstream = await client(`/api/v1/transactions/${encodeURIComponent(canonicalId)}/bitcoin-flow`, "GET");
        if (!upstream.ok) {
          res.status(upstream.status).json({ error: upstream.error });
          return;
        }
        if (!upstream.response.ok) {
          res.status(upstream.response.status).json({ error: "Bitcoin transaction evidence is unavailable" });
          return;
        }
        const payload = await upstream.response.json().catch(() => null);
        const inputs = entriesOf(payload?.inputs);
        const outputs = entriesOf(payload?.outputs);
        if (
          bitcoinHash(payload?.tx_hash) !== expectedHash ||
          payload?.network_id !== blockchainId ||
          payload?.supported !== true ||
          !["available", "unavailable"].includes(payload?.status) ||
          payload?.source !== "bitcoin-core" ||
          inputs === null ||
          outputs === null ||
          (payload.status === "available" && (inputs.length === 0 || outputs.length === 0))
        ) {
          res.status(502).json({ error: "Backend returned inconsistent Bitcoin transaction evidence" });
          return;
        }
        res.json({
          ...base,
          supported: payload.supported,
          status: payload.status,
          ...(typeof payload.reason === "string" ? { reason: payload.reason } : {}),
          source: "bitcoin-core",
          ...(typeof payload.observed_at === "string" ? { observed_at: payload.observed_at } : {}),
          // Nothing from a denied side crosses, including fields added later.
          inputs: base.inputs_visible ? inputs : [],
          outputs: base.outputs_visible ? outputs : [],
        });
      } catch (error: unknown) {
        console.error(`bitcoin flow read failed: ${reasonOf(error)}`);
        res.status(503).json({ error: "Bitcoin transaction evidence is unavailable" });
      }
    },
  });
}
