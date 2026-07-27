import { AdminForthDataTypes, Filters } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";
import { randomUUID } from "crypto";
import { admin } from "../index.js";

async function fillLogicalFromCoin(
  target: { name?: string; symbol?: string; logo_url?: string; yahoo_symbol?: string },
  coinId: string | undefined,
): Promise<{ ok: boolean; error?: string }> {
  if (!coinId) {
    return { ok: false, error: "A coin is required" };
  }
  const coin = await admin.resource("coins").get([Filters.EQ("id", coinId)]);
  if (!coin) {
    return { ok: false, error: "Selected coin was not found" };
  }
  target.name = coin.name;
  target.symbol = coin.symbol;
  target.logo_url = coin.logo_url;
  target.yahoo_symbol = coin.yahoo_symbol;
  return { ok: true };
}

export default {
  dataSource: "maindb",
  table: "tokens",
  resourceId: "tokens",
  label: "Tokens",
  recordLabel: (r) => `${r.name} (${r.symbol})`,
  options: {
    allowedActions: {
      create: false,
      edit: false,
      delete: false,
    },
  },
  columns: [
    {
      name: "id",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      fillOnCreate: () => randomUUID(),
      showIn: {
        list: false,
        edit: false,
        create: false,
      },
    },
    {
      name: "coin_id",
      type: AdminForthDataTypes.STRING,
      required: true,
      foreignResource: {
        resourceId: "coins",
      },
      showIn: {
        show: true,
        list: true,
        filter: true,
        create: true,
        edit: true,
      },
    },
    {
      name: "blockchain_id",
      type: AdminForthDataTypes.STRING,
      required: true,
      foreignResource: {
        resourceId: "blockchains",
      },
      showIn: {
        show: true,
        list: true,
        filter: true,
        create: true,
        edit: true,
      },
    },
    {
      name: "contract_address",
      type: AdminForthDataTypes.STRING,
      editingNote: { create: "Leave empty for a native coin." },
      showIn: {
        show: true,
        list: false,
        edit: true,
        create: true,
      },
    },
    {
      name: "type",
      type: AdminForthDataTypes.STRING,
      editingNote: { create: "Chain standard, e.g. NATIVE, TRC20, ERC20, BEP20." },
      showIn: {
        show: true,
        list: true,
        filter: true,
        create: true,
        edit: true,
      },
    },
    {
      name: "decimals",
      type: AdminForthDataTypes.INTEGER,
      required: true,
      editingNote: { create: "Deployment precision; can differ by chain (e.g. BSC USDT is 18, Tron/ETH USDT is 6)." },
      showIn: {
        show: true,
        list: false,
        create: true,
        edit: true,
      },
    },
    {
      // Filled from the selected coin on save (logical metadata lives on Coin).
      name: "name",
      type: AdminForthDataTypes.STRING,
      showIn: {
        show: true,
        list: true,
        filter: true,
        create: false,
        edit: false,
      },
    },
    {
      // Filled from the selected coin on save.
      name: "symbol",
      type: AdminForthDataTypes.STRING,
      showIn: {
        show: true,
        list: true,
        filter: true,
        create: false,
        edit: false,
      },
    },
    {
      // Denormalized copy of coin.logo_url; managed via the hook, not editable here.
      name: "logo_url",
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      // Denormalized copy of coin.yahoo_symbol; managed via the hook.
      name: "yahoo_symbol",
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      name: "created_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { all: false },
    },
  ],
  hooks: {
    create: {
      beforeSave: async ({ record }: { record: any }) =>
        fillLogicalFromCoin(record, record.coin_id),
    },
    edit: {
      beforeSave: async ({ oldRecord, updates }: { oldRecord: any; updates: any }) =>
        fillLogicalFromCoin(updates, updates.coin_id ?? oldRecord.coin_id),
    },
  },
} as AdminForthResourceInput;
