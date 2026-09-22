import express from "express";
import AdminForth, { Filters, type IAdminUserExpressRequest } from "adminforth";
import type { AdminRuntimeMode } from "../runtimeAdmission.js";
import { fieldKey, resourceKey, sessionCan } from "../permissions.js";
import { foreignKeyOf } from "../custom/addressDisplay.js";
import type { BitcoinFlowEntry } from "../custom/bitcoinFlow.js";
import { explorerTxUrl } from "../custom/explorerLink.js";
import { inModeBlockchainIds } from "../custom/networkMode.js";
import { callFiatless, CONSOLE_API_BASE, isUuid } from "./fiatless.js";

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

function bitcoinHash(value: unknown): string | null {
  if (typeof value !== "string") return null;
  const hash = value.replace(/^0x/i, "");
  return /^[0-9a-f]{64}$/i.test(hash) ? hash.toLowerCase() : null;
}

/** Only contract fields leave the proxy, including on a visible side. */
function entriesOf(value: unknown): BitcoinFlowEntry[] | null {
  if (!Array.isArray(value)) return null;
  const entries: BitcoinFlowEntry[] = [];
  for (const row of value) {
    if (!row || typeof row !== "object" || !Number.isSafeInteger(row.index) || row.index < 0) return null;
    if (row.value_sats !== null && (typeof row.value_sats !== "string" || !/^\d{1,40}$/.test(row.value_sats))) return null;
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
  app.get(
    `${CONSOLE_API_BASE}/transactions/:resourceId/:recordId/bitcoin-flow`,
    admin.express.authorize(async (req: IAdminUserExpressRequest, res: express.Response) => {
      res.setHeader("Cache-Control", "no-store");
      const params = (req as unknown as express.Request).params;
      const resource = String(params.resourceId ?? "") as TransactionResource;
      if (!RESOURCES.includes(resource)) {
        res.status(400).json({ error: "Unsupported transaction resource" });
        return;
      }
      const permission = resourceKey(resource, "show");
      if (!sessionCan(req.adminUser, permission)) {
        res.status(403).json({ error: `Your role does not hold ${permission}` });
        return;
      }
      const recordId = String(params.recordId ?? "");
      if (!recordIdValid(resource, recordId)) {
        res.status(400).json({ error: "Not a transaction record id" });
        return;
      }
      if (mode !== "testnet" && mode !== "mainnet") {
        res.status(503).json({ error: "Console network mode is unavailable" });
        return;
      }

      try {
        // admin.resource().get skips the resource's show hooks, so the network fence is enforced here.
        const record = await admin.resource(resource).get([Filters.EQ("id", recordId)]);
        const blockchainId = foreignKeyOf(record, "blockchain_id");
        const canonicalId = resource === "chain_transactions"
          ? record?.id : foreignKeyOf(record, "chain_transaction_id");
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
          ...(family.code === "bitcoin" && explorerTxUrl(chain.explorer_url, record.tx_hash, "bitcoin") ? { explorer_url: chain.explorer_url } : {}),
          inputs_visible: sessionCan(req.adminUser, fieldKey(resource, SIDE_FIELDS[resource].inputs)),
          outputs_visible: sessionCan(req.adminUser, fieldKey(resource, SIDE_FIELDS[resource].outputs)),
          inputs: [] as BitcoinFlowEntry[],
          outputs: [] as BitcoinFlowEntry[],
        };
        if (!base.supported || mode === "mainnet") {
          res.json({
            ...base,
            status: "unavailable",
            retryable: false,
            reason: base.supported
              ? "Bitcoin transaction evidence is not available on this mainnet deployment."
              : "Input and output evidence applies to Bitcoin transactions only.",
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
          payload?.blockchain_id !== blockchainId ||
          payload?.supported !== true ||
          !["available", "unavailable"].includes(payload?.status) ||
          payload?.source !== "bitcoin-core" || inputs === null || outputs === null ||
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
        console.error(`bitcoin flow read failed: ${error instanceof Error ? error.message : String(error)}`);
        res.status(503).json({ error: "Bitcoin transaction evidence is unavailable" });
      }
    }),
  );
}
