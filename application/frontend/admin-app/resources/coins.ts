import { AdminForthDataTypes } from "adminforth";
import type {
  AdminForthResource,
  AdminForthResourceColumn,
  AdminForthResourceInput,
  AdminUser,
  IAdminForth,
} from "adminforth";
import ForeignInlineListPlugin from "@adminforth/foreign-inline-list";
import { callFiatless } from "../api/fiatless.js";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { sessionCan } from "../permissions.js";

const isRecord = (value: unknown): value is Record<string, unknown> =>
  typeof value === "object" && value !== null && !Array.isArray(value);

// Every field is public registry data, so the body doubles as the audit row.
function coinRequestFromRecord(record: Record<string, unknown>) {
  const text = (field: string) => (typeof record[field] === "string" ? (record[field] as string) : "");
  const meta = record.meta;
  return {
    code: text("code"),
    name: text("name"),
    symbol: text("symbol"),
    logo_url: text("logo_url"),
    is_active: record.is_active === true,
    rate_sources: isRecord(meta) && isRecord(meta.rate_sources) ? meta.rate_sources : {},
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

  const upstream = await callFiatless("/api/v1/coins", "POST", body);
  if (!upstream.ok) return { ok: false, error: upstream.error };
  const answer: unknown = await upstream.response.json().catch(() => null);
  const id = isRecord(answer) && typeof answer.id === "string" ? answer.id : "";
  if (upstream.response.status === 201 && id !== "") {
    return { ok: false, error: null, redirectToRecordId: id };
  }
  const stated = isRecord(answer) && typeof answer.error === "string" && answer.error !== "" ? answer.error : "";
  return { ok: false, error: stated || `Backend answered ${upstream.response.status}` };
}

// Coins are logical assets (USDT, ETH); their per-network deployments are the Tokens resource.
export default {
  dataSource: "maindb",
  table: "coins",
  resourceId: "coins",
  label: "Coins",
  recordLabel: (r) => `${r.name} (${r.symbol})`,
  options: {
    allowedActions: {
      edit: false,
      delete: false,
    },
    defaultSort: { columnName: "symbol", direction: "asc" },
    showFieldGroups: [
      { groupName: "Coin", columns: ["name", "symbol", "is_active"] },
      { groupName: "Market reference sources", columns: ["meta"] },
      { groupName: "Network deployments", columns: [], noTitle: true },
      { groupName: "Registry details", columns: ["id", "code", "logo_url"] },
    ],
  },
  plugins: [
    new ForeignInlineListPlugin({
      foreignResourceId: "tokens",
      placeInGroup: { name: "Network deployments", position: 0 },
      modifyTableResourceConfig: (resourceConfig: AdminForthResource) => {
        const coinIdColumn = resourceConfig.columns.find(
          (column: AdminForthResourceColumn) => column.name === "coin_id",
        );
        if (coinIdColumn) {
          coinIdColumn.showIn = {
            show: true,
            list: false,
            edit: true,
            create: true,
            filter: false,
          };
        }
        resourceConfig.options!.listPageSize = 5;
      },
    }),
  ],
  columns: [
    {
      // No fillOnCreate: the backend derives the id from the code.
      name: "id",
      label: "Coin ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      showIn: { list: false, edit: false, create: false },
    },
    {
      name: "coin",
      label: "Coin",
      type: AdminForthDataTypes.STRING,
      virtual: true,
      showIn: {
        show: false,
        list: true,
        filter: false,
        edit: false,
        create: false,
      },
      components: {
        list: {
          file: "@@/IdentityCell.vue",
        },
      },
    },
    {
      name: "code",
      label: "Registry code",
      type: AdminForthDataTypes.STRING,
      required: true,
      isUnique: true,
      editingNote: {
        create:
          "1-64 lowercase letters, digits, '-' or '_'; the backend trims and lowercases what you type. " +
          "The code is the coin's stable identity and cannot be changed later.",
      },
      showIn: { list: false },
    },
    {
      name: "name",
      type: AdminForthDataTypes.STRING,
      required: true,
      showIn: { list: false },
    },
    {
      name: "symbol",
      type: AdminForthDataTypes.STRING,
      required: true,
      showIn: { list: false },
    },
    {
      name: "logo_url",
      label: "Logo file",
      type: AdminForthDataTypes.STRING,
      editingNote: {
        create: "Optional. A file the backend serves from /static/, e.g. /static/usdt.svg; anything else is refused.",
      },
      showIn: { list: false },
    },
    {
      name: "meta",
      label: "Provider mappings",
      type: AdminForthDataTypes.JSON,
      // Must show on create, or AdminForth refuses the value as "restricted from creation".
      showIn: { show: true, list: false, filter: false, edit: false, create: true },
      components: {
        create: { file: "@@/RateSources.vue" },
        show: { file: "@@/CoinRateSources.vue" },
      },
    },
    {
      name: "is_active",
      label: "Enabled",
      type: AdminForthDataTypes.BOOLEAN,
      required: true,
      suggestOnCreate: true,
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
