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

/**
 * The create form's record as the backend's CreateCoinRequestBody. `meta` is
 * what RateSources.vue emitted, `{ rate_sources: { provider: instrument } }`;
 * a form whose rate inputs were never touched carries no meta at all. Every
 * field is public registry data, so the whole body is also the audit row.
 */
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

/**
 * The console's database role holds SELECT only on `coins`, so AdminForth's
 * own INSERT would be refused by Postgres. This hook creates through the
 * backend instead and aborts AdminForth's write: `{ ok: false, error: null,
 * redirectToRecordId }` is the shape createResourceRecord (adminforth/dist/
 * index.js) treats as "created programmatically" — it answers the SPA with
 * error 'Operation aborted by hook' plus that id, which CreateView.vue takes
 * as success and opens the show page for. Any other non-empty error is shown
 * on the form, which stays filled in for the operator to fix and resubmit.
 *
 * The id is the backend's: it derives it from the code
 * (constants.DeriveCoinID), so a created coin and a seeded one stay the same
 * kind of row. The console never invents one.
 */
async function createCoinThroughBackend({
  record,
  adminUser,
  adminforth,
}: {
  record: Record<string, unknown>;
  adminUser: AdminUser;
  adminforth: IAdminForth;
}) {
  // The Create button is already gated by `coins:create` -- withPermissionGates
  // binds every resource action in index.ts -- and this is the same key checked
  // again on the request itself, because the button only decides rendering.
  if (!sessionCan(adminUser, "coins:create")) {
    return { ok: false, error: "Your role does not hold coins:create" };
  }
  const body = coinRequestFromRecord(record);

  // Evidence first: the call carries a static service key, so the backend
  // cannot name a person. The backend trims and lowercases the code before it
  // becomes the identity, so the row names the coin the way the registry will.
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
  // The backend's own words, verbatim: they name the provider or the duplicate.
  const stated = isRecord(answer) && typeof answer.error === "string" && answer.error !== "" ? answer.error : "";
  return { ok: false, error: stated || `Backend answered ${upstream.response.status}` };
}

// Coins are the logical assets (USDT, ETH, …). Their per-network deployments are
// the Tokens resource, which links back here via coin_id.
export default {
  dataSource: "maindb",
  table: "coins",
  resourceId: "coins",
  label: "Coins",
  recordLabel: (r) => `${r.name} (${r.symbol})`,
  options: {
    // The console's database role holds SELECT only on coins. Create is
    // AdminForth's own page, whose write the beforeSave hook above hands to
    // the backend; edit and delete have no such door yet.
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
      // No fillOnCreate: the backend derives the id from the code, and the
      // hook aborts AdminForth's write before one could be filled in anyway.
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
      // Shown on create so the create endpoint accepts the value: a column
      // hidden there is refused as "restricted from creation".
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
