import { AdminForthDataTypes } from "adminforth";
import type {
  AdminForthResourceInput,
  AdminUser,
  IAdminForth,
} from "adminforth";
import { createCoin } from "../api/publicApi.js";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { errorMessageOf } from "../custom/withdrawalForm.js";
import { sessionCan } from "../permissions.js";

const isRecord = (value: unknown): value is Record<string, unknown> =>
  typeof value === "object" && value !== null && !Array.isArray(value);

// Every field is public registry data, so the body doubles as the audit row.
function coinRequestFromRecord(record: Record<string, unknown>) {
  const text = (field: string) => (typeof record[field] === "string" ? (record[field] as string) : "");
  return {
    code: text("code"),
    name: text("name"),
    symbol: text("symbol"),
    logo_url: text("logo_url"),
    rate_sources: isRecord(record.rate_sources) ? record.rate_sources : {},
  };
}

// The console's role cannot INSERT coins, so this creates through the backend and aborts AdminForth's write;
// { ok: false, error: null, redirectToRecordId } is how AdminForth reports "created programmatically".
async function createCoinThroughBackend({
  record,
  adminUser,
  adminforth,
}: {
  record: Record<string, unknown>;
  adminUser: AdminUser;
  adminforth: IAdminForth;
}) {
  // Re-checked on the request: the gate on the button only decides rendering.
  if (!sessionCan(adminUser, "coins:create")) {
    return { ok: false, error: "Your role does not hold coins:create" };
  }
  const body = coinRequestFromRecord(record);
  // The backend takes text instruments only: anything else would stay in the audit row it then refuses.
  if (!Object.values(body.rate_sources).every((instrument) => typeof instrument === "string")) {
    return { ok: false, error: "Each price source names its provider's instrument as text." };
  }

  // Audit first (the service key cannot name a person), naming the code as the backend will normalise it.
  const code = body.code.trim().toLowerCase();
  const recorded = await guardWithAudit(
    adminforth.resource("audit_events") as unknown as ConsoleAuditSink,
    {
      adminUser,
      action: "coins.create",
      targetType: "coin",
      targetId: code === "" ? "unspecified" : code,
      after: body,
    },
  );
  if (!recorded.ok) return recorded;

  const answer = await createCoin(body);
  const id = typeof answer.body.id === "string" ? answer.body.id : "";
  if (answer.status === 201 && id !== "") {
    return { ok: false, error: null, redirectToRecordId: id };
  }
  return { ok: false, error: errorMessageOf(answer.body, answer.status) };
}

// Coins are logical assets (USDT, ETH); the Assets page lists each one's deployments from chain_assets.
export default {
  dataSource: "maindb",
  table: "coins",
  resourceId: "coins",
  label: "Assets",
  recordLabel: (r) => `${r.name} (${r.symbol})`,
  options: {
    allowedActions: {
      edit: false,
      delete: false,
    },
    defaultSort: { columnName: "symbol", direction: "asc" },
    showFieldGroups: [
      { groupName: "Asset", columns: ["name", "symbol"] },
      { groupName: "Price sources", columns: ["rate_sources"] },
      { groupName: "Identifiers", columns: ["id", "code", "logo_url"] },
    ],
  },
  columns: [
    {
      // No fillOnCreate: the backend derives the id from the code.
      name: "id",
      label: "Asset ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      showIn: { list: false, edit: false, create: false },
    },
    {
      name: "code",
      label: "Code",
      type: AdminForthDataTypes.STRING,
      maxLength: 100, // ck_coins_code_length
      required: true,
      isUnique: true,
      editingNote: { create: "Lowercase, 1–64 chars (a–z, 0–9, - _). Permanent." },
      showIn: { list: false },
    },
    {
      name: "name",
      type: AdminForthDataTypes.STRING,
      maxLength: 255, // ck_coins_name_length
      required: true,
      showIn: { list: false },
    },
    {
      name: "symbol",
      type: AdminForthDataTypes.STRING,
      maxLength: 50, // ck_coins_symbol_length
      required: true,
      showIn: { list: false },
    },
    {
      name: "logo_url",
      label: "Logo file",
      type: AdminForthDataTypes.STRING,
      editingNote: { create: "Optional, e.g. /static/usdt.svg." },
      showIn: { list: false },
    },
    {
      name: "rate_sources",
      label: "Price sources",
      type: AdminForthDataTypes.JSON,
      // Must show on create, or AdminForth refuses the value as "restricted from creation".
      showIn: { show: true, list: false, filter: false, edit: false, create: true },
      components: {
        create: { file: "@@/RateSources.vue" },
        show: { file: "@@/CoinRateSources.vue" },
      },
    },
    {
      name: "created_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { all: false },
    },
    {
      name: "updated_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { all: false },
    },
  ],
  hooks: {
    create: {
      beforeSave: createCoinThroughBackend,
    },
  },
} as AdminForthResourceInput;
