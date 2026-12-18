import { randomUUID } from "node:crypto";
import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput, AdminUser, IAdminForth } from "adminforth";
import { PRICE_SOURCES_KEY } from "../api/assets.js";
import { createCoin } from "../api/publicApi.js";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { errorMessageOf } from "../../custom/shared/withdrawalForm.js";
import { sessionCan } from "../permissions.js";
import { stepUpHook } from "../stepUp.js";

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
  extra,
}: {
  record: Record<string, unknown>;
  adminUser: AdminUser;
  adminforth: IAdminForth;
  extra?: any;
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
  if (Object.keys(body.rate_sources).length > 0 && !sessionCan(adminUser, PRICE_SOURCES_KEY)) {
    return { ok: false, error: `Your role does not hold ${PRICE_SOURCES_KEY}` };
  }

  // Audit first (the service key cannot name a person), naming the code as the backend will normalise it; the backend
  // takes the person from this row and refuses a body it does not record.
  const code = body.code.trim().toLowerCase();
  // Price sources take a fresh second-factor code, as at the /coins door.
  if (Object.keys(body.rate_sources).length > 0) {
    const confirmed = await stepUpHook({ adminforth, adminUser, extra }, `Create coin ${code} with its price sources`);
    if (!confirmed.ok) return confirmed;
  }
  const auditEventId = randomUUID();
  const recorded = await guardWithAudit(
    adminforth.resource("audit_events") as unknown as ConsoleAuditSink,
    {
      adminUser,
      action: "coins.create",
      targetType: "coin",
      targetId: code === "" ? "unspecified" : code,
      after: body,
    },
    auditEventId,
  );
  if (!recorded.ok) return recorded;

  const answer = await createCoin({ ...body, console_audit_event_id: auditEventId });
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
        create: { file: "@@/components/RateSources.vue" },
        show: { file: "@@/components/CoinRateSources.vue" },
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
