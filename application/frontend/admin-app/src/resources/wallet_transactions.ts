import { AdminForthDataTypes, AdminForthFilterOperators } from "adminforth";
import type {
  AdminForthResourceInput,
  AfterDataSourceResponseFunction,
  BeforeDataSourceRequestFunction,
  IAdminForth,
} from "adminforth";

import type { AdminRuntimeMode } from "../runtimeAdmission.js";
import {
  ADDRESSES_UNRESOLVED,
  ADDRESS_ANNOTATIONS,
  HELD_PAYMENT_ANNOTATION,
  OWN_WALLET_ANNOTATION,
  foreignKeyOf,
  shortAddress,
} from "../../custom/shared/addressDisplay.js";
import { NETWORK_MODE_ENUM, NETWORK_MODE_FIELD } from "../../custom/shared/networkMode.js";
import { TRANSACTION_STATES, transactionStateBadge } from "../../custom/shared/transactionState.js";
import { fieldKey, sensitiveColumn, sessionCan } from "../permissions.js";
import { annotateNetworks, filterByNetworkMode } from "./networkFence.js";
import { reasonOf } from "../logSafe.js";

// public.wallet_transactions is read-only for the console's DB role; the action flags below are only UI.

// Case-folded: EVM addresses appear both EIP-55 and lowercase; base58 checksums make folding safe elsewhere.
// On failure rows are marked unresolved, not bare: bare would show our own treasury as an external party.
const addressColumns = ["sender_address", "recipient_address"] as const;

// Each by its key: a send the lane linked, with the address it paid, and on Bitcoin any version of the run that landed,
// whose recipient the transaction names itself.
export const HELD_PAYMENT_SENDS_SQL = `
  SELECT sent.chain_transaction_id::text AS id, sent.destination_address AS address
    FROM public.withdrawals AS sent
   WHERE sent.chain_transaction_id = ANY($1::uuid[]) AND sent.payment_hold_id IS NOT NULL
  UNION
  SELECT landed.id::text, NULL
    FROM public.chain_transactions AS landed
    JOIN public.bitcoin_sweep_intents AS version
      ON version.blockchain_id = landed.blockchain_id AND version.txid = landed.tx_hash
    JOIN public.bitcoin_sweep_runs AS run ON run.id = version.run_id AND run.payment_hold_id IS NOT NULL
   WHERE landed.id = ANY($1::uuid[])`;

async function annotateHeldPayments(rows: Record<string, unknown>[], adminforth: IAdminForth) {
  const ids = [...new Set(rows.map((row) => foreignKeyOf(row, "chain_transaction_id")).filter((id) => id !== null))];
  if (ids.length === 0) return;
  const client = adminforth.resource("wallets").dataConnector.client;
  const { rows: sends } = await client.query(HELD_PAYMENT_SENDS_SQL, [ids]);
  const sent = new Map<string | null, string | null>(
    sends.map((send: { id: string; address: string | null }) => [send.id, send.address]),
  );
  for (const row of rows) {
    const id = foreignKeyOf(row, "chain_transaction_id");
    row[HELD_PAYMENT_ANNOTATION] = sent.has(id);
    // A token's transaction names the token's contract, Solana's names nobody. A withheld recipient has no key here.
    if ("recipient_address" in row) row.recipient_address = sent.get(id) ?? row.recipient_address;
  }
}

// The newest thousand: a search for less than an address matches them all.
export const HELD_PAYMENT_SENDS_TO_SQL = `
  SELECT sent.chain_transaction_id::text AS id
    FROM public.withdrawals AS sent
   WHERE sent.payment_hold_id IS NOT NULL AND sent.chain_transaction_id IS NOT NULL
     AND sent.destination_address ILIKE '%' || $1 || '%'
   ORDER BY sent.created_at DESC
   LIMIT 1000`;

type SubFilter = { field?: string; operator: string; value?: unknown; subFilters?: SubFilter[] };

// The search finds a held payment's send by the address its row shows. AdminForth has refused the recipient's filter
// already where the session may not read it.
export const searchHeldPaymentSends: BeforeDataSourceRequestFunction = async ({ query, adminforth }) => {
  const filters: SubFilter[] = Array.isArray(query?.filters) ? query.filters : [];
  for (const { subFilters } of filters) {
    const recipient = subFilters?.find((filter) => filter.field === "recipient_address");
    if (!subFilters || !recipient) continue;
    try {
      const client = adminforth.resource("wallets").dataConnector.client;
      const { rows } = await client.query(HELD_PAYMENT_SENDS_TO_SQL, [recipient.value]);
      const value = rows.map((sent: { id: string }) => sent.id);
      if (value.length > 0)
        subFilters.push({ field: "chain_transaction_id", operator: AdminForthFilterOperators.IN, value });
    } catch (error: unknown) {
      // Without them the search would answer that the money never went there.
      console.error(`held payment search failed: ${reasonOf(error)}`);
      return { ok: false, error: "Transactions are unavailable" };
    }
  }
  return { ok: true };
};

const annotateMovements: AfterDataSourceResponseFunction = async ({ response, adminforth }) => {
  const rows: Record<string, unknown>[] = Array.isArray(response) ? response : [];
  if (rows.length === 0) return { ok: true };
  try {
    await annotateNetworks(rows, adminforth);
  } catch (error: unknown) {
    // The rows still render; only the chain name, logo and explorer link are missing.
    console.error(`transaction network lookup failed: ${reasonOf(error)}`);
  }
  try {
    await annotateHeldPayments(rows, adminforth);
  } catch (error: unknown) {
    // The rows still render; only the chip on a held payment's send is missing.
    console.error(`held payment lookup failed: ${reasonOf(error)}`);
  }

  const probes = new Set<string>();
  for (const row of rows) {
    for (const column of addressColumns) {
      const value = row[column];
      if (typeof value === "string" && value.length > 0) {
        probes.add(value);
        probes.add(value.toLowerCase());
      }
    }
  }
  if (probes.size === 0) return { ok: true };

  try {
    // Uncapped: an address is unique per network only, so one probe can match several wallets.
    const ours = await adminforth
      .resource("wallets")
      .list(
        [{ field: "address", operator: AdminForthFilterOperators.IN, value: [...probes] }],
        undefined,
        undefined,
        [],
        ["id", "address"],
      );
    const walletByAddress = new Map<string, string>();
    for (const wallet of ours) {
      if (typeof wallet?.address === "string" && typeof wallet?.id === "string") {
        walletByAddress.set(wallet.address.toLowerCase(), wallet.id);
      }
    }
    for (const row of rows) {
      for (const column of addressColumns) {
        const value = row[column];
        const owner = typeof value === "string" ? walletByAddress.get(value.toLowerCase()) : undefined;
        row[ADDRESS_ANNOTATIONS[column]] = owner ?? null;
      }
    }
  } catch (error: unknown) {
    console.error(`address ownership lookup failed: ${reasonOf(error)}`);
    for (const row of rows) {
      row[ADDRESSES_UNRESOLVED] = true;
    }
  }
  return { ok: true };
};

// A movement's own wallet is where its money landed or left from; a transaction's recipient can be a token contract.
// Ours, so only for a session that may read wallet addresses (field:wallets.address covers every one of them).
export const annotateOwnWallet: AfterDataSourceResponseFunction = async ({ response, adminforth, adminUser }) => {
  const rows: Record<string, unknown>[] = Array.isArray(response) ? response : [];
  if (rows.length === 0 || !sessionCan(adminUser, fieldKey("wallets", "address"))) return { ok: true };
  const ids = [
    ...new Set(rows.map((row) => row.wallet_id).filter((id): id is string => typeof id === "string" && id !== "")),
  ];
  if (ids.length === 0) return { ok: true };
  try {
    const wallets = await adminforth
      .resource("wallets")
      .list(
        [{ field: "id", operator: AdminForthFilterOperators.IN, value: ids }],
        undefined,
        undefined,
        [],
        ["id", "address"],
      );
    const byId = new Map(wallets.map((wallet: { id?: unknown; address?: unknown }) => [wallet?.id, wallet?.address]));
    for (const row of rows) {
      const address = byId.get(row.wallet_id);
      row[OWN_WALLET_ANNOTATION] = typeof address === "string" && address !== "" ? address : null;
    }
  } catch (error: unknown) {
    // The page reads Withheld for its own side rather than guess it.
    console.error(`own wallet lookup failed: ${reasonOf(error)}`);
  }
  return { ok: true };
};

export default (mode: AdminRuntimeMode): AdminForthResourceInput => ({
  dataSource: "maindb",
  table: "wallet_transactions",
  resourceId: "wallet_transactions",
  label: "Transactions",
  recordLabel: (r) => `Transaction ${shortAddress(r.tx_hash || r.id)}`,
  options: {
    allowedActions: {
      create: false,
      edit: false,
      delete: false,
    },
    // event_time is block time, so this is chain order.
    defaultSort: { columnName: "event_time", direction: "desc" },
  },
  // The list is custom/pages/Transactions.vue, the show page custom/pages/TransactionDetail.vue: both read through these hooks.
  hooks: {
    list: {
      beforeDatasourceRequest: [filterByNetworkMode(mode), searchHeldPaymentSends],
      afterDatasourceResponse: annotateMovements,
    },
    show: {
      beforeDatasourceRequest: filterByNetworkMode(mode),
      afterDatasourceResponse: [annotateMovements, annotateOwnWallet],
    },
  },
  columns: [
    {
      name: "id",
      label: "Movement ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "event_time",
      label: "Time",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "blockchain_id",
      label: "Network",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
    },
    {
      // STRING, never DECIMAL: AdminForth's ValueRenderer parseFloats decimals, and no amount here is ever a float.
      name: "wallet_amount",
      label: "Amount",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true, filter: false },
    },
    {
      name: "symbol",
      label: "Asset",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
      name: "counterparty",
      label: "Counterparty",
      virtual: true,
      type: AdminForthDataTypes.STRING,
      showIn: { list: true, show: false, filter: false, create: false, edit: false },
    },
    {
      name: "tx_hash",
      label: "Transaction",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
      name: "state",
      label: "Status",
      type: AdminForthDataTypes.STRING,
      enum: TRANSACTION_STATES.map((value) => ({ value, label: transactionStateBadge(value).label })),
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "scanner_stale",
      label: "Scanner",
      type: AdminForthDataTypes.STRING,
      enum: [
        { value: false, label: "Scanning" },
        { value: true, label: "Stale" },
      ],
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "current_confirmation_count",
      label: "Confirmations",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      // Declared for the confirmation counts: AdminForth fetches every declared column for a list, whatever showIn says.
      name: "required_confirmation_count",
      label: "Required Confirmations",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: NETWORK_MODE_FIELD,
      label: "Network",
      type: AdminForthDataTypes.STRING,
      virtual: true,
      enum: [...NETWORK_MODE_ENUM],
      showIn: { filter: true, list: false, show: false, create: false, edit: false },
    },
    {
      name: "sender_address",
      label: "From",
      type: AdminForthDataTypes.STRING,
      ...sensitiveColumn("wallet_transactions", "sender_address", { list: false }),
    },
    {
      name: "recipient_address",
      label: "To",
      type: AdminForthDataTypes.STRING,
      ...sensitiveColumn("wallet_transactions", "recipient_address", { list: false }),
    },
    {
      name: "fee",
      label: "Network fee",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "confirmed_at",
      label: "Confirmed At",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "block_position",
      label: "Block",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      // Plain strings, not foreign resources: the wallet screen's link filters on the raw uuid.
      name: "wallet_id",
      label: "Wallet ID",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
      name: "chain_asset_id",
      label: "Chain asset ID",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
      name: "chain_transaction_id",
      label: "Canonical Transaction",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "chain_transactions" },
      showIn: { show: true, list: false, filter: true },
    },
  ],
});
