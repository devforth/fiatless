import express from "express";
import AdminForth, { AdminForthFilterOperators } from "adminforth";
import type { AdminForthConfigMenuItem, IAdminForth } from "adminforth";
import usersResource from "./resources/adminuser.js";
import chainsResource from "./resources/chains.js";
import blockchainsResource from "./resources/blockchains.js";
import coinsResource from "./resources/coins.js";
import tokensResource from "./resources/tokens.js";
import chainTransactionsResource from "./resources/chain_transactions.js";
import confirmationPolicyHeadsResource from "./resources/confirmation_policy_heads.js";
import walletsResource from "./resources/wallets.js";
import walletTransactionsResource from "./resources/wallet_transactions.js";
import withdrawalsResource from "./resources/withdrawals.js";
import depositWalletsResource from "./resources/deposit_wallets.js";
import chainSyncCheckpointsResource from "./resources/chain_sync_checkpoints.js";
import reconciliationCasesResource from "./resources/outbound_reconciliation_cases.js";
import reorgCasesResource from "./resources/outbound_canonical_reorg_cases.js";
import auditEventsResource from "./resources/audit_events.js";
import adminRolesResource, { setPermissionCatalog } from "./resources/admin_roles.js";
import { fileURLToPath } from "url";
import path from "path";
import { initInternalApi } from "./api/fiatless.js";
import { initSweepsApi } from "./api/sweeps.js";
import { randomBytes } from "node:crypto";
import {
  bootstrapAdminUser,
  describeGeneratedCredential,
  generateBootstrapPassword,
} from "./bootstrapAdmin.js";
import { readAdminRuntimeConfig } from "./runtimeAdmission.js";
import {
  catalogInputFromConfig,
  catalogOf,
  permissionResolvingHook,
  withMenuVisibility,
  withPermissionGates,
} from "./permissions.js";
import { seedConsoleRoles, seedRoleGrants } from "./seedRoles.js";
import { CONSOLE_BASE_URL } from "./custom/consoleUrl.js";

const isDirectRun = fileURLToPath(import.meta.url) === path.resolve(process.argv[1]);
// AdminForth imports this module while bundling the SPA. Runtime startup takes
// the fail-closed branch; the CLI-only placeholder is never used to connect.
const runtimeConfig = isDirectRun
  ? readAdminRuntimeConfig(process.env)
  : {
      databaseUrl: "postgresql://fiatless_admin@localhost/fiatless",
      mode: "testnet" as const,
    };
const appMode = runtimeConfig.mode;

/**
 * Pages that are not resources. Declared here rather than inline in the config
 * because the permission catalog derives a `page:` key from each one, and two
 * lists of pages would drift.
 */
const CONSOLE_PAGES = [
  {
    path: "/rates",
    component: { file: "@@/Rates.vue", meta: { mode: appMode } },
  },
];

/**
 * Every resource, with every action bound to `<resourceId>:<action>`.
 *
 * The gates are installed here, once, rather than in each resource file: what
 * makes the matrix trustworthy is that a resource CANNOT be registered without
 * one. A resource file that declares an action `false` keeps it off; everything
 * else becomes a permission somebody has to hold, including the actions a
 * resource says nothing about.
 */
const consoleResources = withPermissionGates([
  usersResource,
  adminRolesResource,
  chainsResource,
  blockchainsResource,
  coinsResource,
  tokensResource,
  chainTransactionsResource,
  confirmationPolicyHeadsResource,
  walletsResource,
  walletTransactionsResource(appMode),
  withdrawalsResource,
  depositWalletsResource,
  chainSyncCheckpointsResource,
  reconciliationCasesResource,
  reorgCasesResource,
  auditEventsResource,
]);

/**
 * The sidebar.
 *
 * Every entry is hidden from a session that cannot open it -- see
 * withMenuVisibility, which binds a resource entry to `<resourceId>:list` and a
 * page entry to `page:<path>`, and resolves a heading to whether anything under
 * it survived. Before that existed every role saw every entry, including Users,
 * and learned it was refused by clicking.
 *
 * The first group carries a heading of its own so that every entry belongs to
 * one: the permission catalog groups its matrix by these headings, and an
 * entry above the first heading would land in a section called "Other".
 */
const CONSOLE_MENU: AdminForthConfigMenuItem[] = [
    { type: "heading", label: "LEDGER" },
    {
      label: "Chains",
      icon: "hugeicons:blockchain-04",
      resourceId: "chains",
    },
    // The concrete networks, and the only page that renders the "Add EVM
    // Chain" dialog: a resource's list-page injections do not appear in the
    // inline table on a Chain's show page, so without this entry the dialog
    // was reachable by typing /admin/resource/blockchains and nothing else.
    {
      label: "Blockchains",
      icon: "hugeicons:blockchain-06",
      resourceId: "blockchains",
    },
    {
      label: "Coins",
      icon: "token:btc",
      resourceId: "coins",
    },
    {
      label: "Rates",
      icon: "hugeicons:money-send-square",
      path: "/rates",
    },
    // Every movement of every tracked wallet, withdrawals included: a
    // withdrawal is an outbound transaction of the main wallet and appears
    // here as one. chain_transactions carries the same transactions one row
    // each, without the amount or the asset, and stays reachable as this
    // screen's "Canonical Transaction" link rather than as a sidebar entry of
    // its own.
    {
      label: "Transactions",
      icon: "hugeicons:checkmark-badge-01",
      resourceId: "wallet_transactions",
      // The sidebar link arrives with the Network filter already set to this
      // deployment's own network, so the default reads as a filter the operator
      // can see and change rather than as rows that are quietly missing.
      // MenuLink.vue passes `url` straight to RouterLink, and the router's base
      // is already the console's, so this is base-relative. ListView.init()
      // JSON.parses the value, which is why the mode is quoted.
      url: `/resource/wallet_transactions?filter__network_mode__eq=${encodeURIComponent(JSON.stringify(appMode))}`,
    },
    {
      label: "Confirmation Policies",
      icon: "hugeicons:settings-02",
      resourceId: "confirmation_policy_heads",
    },
    {
      label: "Wallets",
      icon: "flowbite:wallet-solid",
      resourceId: "wallets",
    },
    {
      label: "Withdrawals",
      icon: "hugeicons:money-send-square",
      resourceId: "withdrawals",
    },
    {
      label: "Deposit Wallets",
      icon: "hugeicons:money-receive-square",
      resourceId: "deposit_wallets",
    },
    { type: "heading", label: "OPERATIONS" },
    {
      label: "Chain Sync",
      icon: "hugeicons:radar-01",
      resourceId: "chain_sync_checkpoints",
    },
    {
      label: "Reconciliation Cases",
      icon: "hugeicons:alert-02",
      resourceId: "outbound_reconciliation_cases",
    },
    {
      label: "Reorg Cases",
      icon: "hugeicons:git-branch",
      resourceId: "outbound_canonical_reorg_cases",
    },
    {
      label: "Audit Events",
      icon: "hugeicons:note-01",
      resourceId: "audit_events",
    },
    { type: "heading", label: "SYSTEM" },
    {
      label: "Users",
      icon: "flowbite:user-solid",
      resourceId: "admin_users",
    },
    // The matrix that decides what every entry above is worth. It sits with
    // Users because the two are one duty: who holds an account, and what an
    // account may do.
    {
      label: "Roles",
      icon: "hugeicons:shield-key",
      resourceId: "admin_roles",
    },
];

/**
 * The permission matrix's own shape, derived once from the configuration it
 * governs and handed to the editor component.
 *
 * It has to be computed here rather than inside resources/admin_roles.ts
 * because it describes every resource including that one: a module cannot
 * derive a catalog that contains itself while it is still being defined.
 */
const permissionCatalog = catalogOf(
  catalogInputFromConfig({
    resources: consoleResources,
    menu: CONSOLE_MENU,
    customization: { customPages: CONSOLE_PAGES },
  }),
);
setPermissionCatalog(permissionCatalog);

export const admin = new AdminForth({
  baseUrl: CONSOLE_BASE_URL,
  auth: {
    usersResourceId: "admin_users",
    usernameField: "email",
    passwordHashField: "password_hash",
    // 12 hours is one shift: an operator working an incident is not logged out
    // mid-repair, and a session does not outlive the person's access.
    rememberMeDuration: "12h",
    loginBackgroundImage: "@@/assets/login-background.png",
    /**
     * The one read that turns a role name into a set of permission keys, run
     * once per authorized request and attached to the session.
     *
     * AdminForth reloads `dbUser` from the database on every authorized request
     * (auth.verify -> getUserByPk), so this sits beside a read that was already
     * happening and the pair is always current: a role edited a second ago
     * applies to the holder's next click, with no cache to invalidate.
     *
     * Attaching it to `adminUser` rather than to `adminUser.dbUser` is load
     * bearing. restApi strips every `dbUser` key that is not a declared,
     * non-backendOnly column before the session reaches the browser, but the
     * rest of the object is sent as-is -- so this is how the console's own Vue
     * panels learn what the human may do, instead of comparing role strings
     * they had to keep in step by hand (see custom/can.ts).
     *
     * Never denies. A role with no grants reaches a console with nothing in it,
     * which is the honest rendering of an account that may do nothing; refusing
     * the session instead would log the human out of a screen that could have
     * told them why. Both seeded roles hold something, and `security_admin`
     * holds everything.
     */
    adminUserAuthorize: [
      permissionResolvingHook((adminforth) => ({
        get: (name: string) =>
          (adminforth as IAdminForth)
            .resource("admin_roles")
            .get([{ field: "name", operator: AdminForthFilterOperators.EQ, value: name }]),
      })),
    ],
  },
  customization: {
    brandName: "Fiatless",
    title: "Fiatless",
    favicon: "@@/assets/favicon.png",
    brandLogo: "@@/assets/logo.svg",
    // A spelled month, and the year with it: these are block times, often
    // months old, and "26 Mar" alone does not say which year. custom/
    // consoleDate.ts renders the same shape for the panels that format their
    // own dates.
    datesFormat: "DD MMM YYYY",
    // "HH" is the 24-hour clock and "a" is the am/pm marker, so the two
    // together rendered "23:16 pm" on every timestamp in the console. 24-hour
    // it is, matching the day-first date above and custom/consoleDate.ts.
    timeFormat: "HH:mm",
    showBrandNameInSidebar: true,
    emptyFieldPlaceholder: "-",
    customPages: CONSOLE_PAGES,
    globalInjections: {
      header: [
        {
          file: "@@/ModeBadge.vue",
          meta: {
            mode: appMode,
          },
        },
      ],
    },
    styles: {
      colors: {
        light: {
          primary: "#1a56db",
          sidebar: { main: "#f9fafb", text: "#213045" },
        },
        dark: {
          primary: "#82ACFF",
          sidebar: { main: "#1f2937", text: "#9ca3af" },
        },
      },
    },
  },
  dataSources: [
    {
      id: "maindb",
      url: runtimeConfig.databaseUrl,
    },
  ],
  // No wallet_sync_cursors resource: the table has no writer.
  resources: consoleResources,
  menu: withMenuVisibility(CONSOLE_MENU),
});

async function startAdminApp(): Promise<void> {
  const app = express();
  app.use(express.json());

  initInternalApi(app, admin);
  initSweepsApi(app, admin);

  const port = 3500;

  await admin.discoverDatabases();

  // Before the first account, because that account names a role and the
  // foreign key means the row has to be there. Migration 19 seeds
  // `security_admin`; these two are conveniences, created only if absent, so a
  // role whose permissions were tuned from the console is never reconciled
  // back to the code that first proposed it.
  const seeded = await seedConsoleRoles(
    {
      get: (name) =>
        admin
          .resource("admin_roles")
          .get([{ field: "name", operator: AdminForthFilterOperators.EQ, value: name }]),
      create: (record) => admin.resource("admin_roles").create(record as never),
      // Migration 19 writes a placeholder row for every role a live account
      // already named, so that the foreign key can be added; this is what
      // turns that placeholder into the grant list.
      fill: (name, permissions) =>
        admin.resource("admin_roles").update(name, { permissions } as never),
    },
    seedRoleGrants(
      catalogInputFromConfig({
        resources: consoleResources,
        menu: CONSOLE_MENU,
        customization: { customPages: CONSOLE_PAGES },
      }),
    ),
  );
  if (seeded.created.length > 0) {
    console.log(`Created console roles: ${seeded.created.join(", ")}`);
  }
  if (seeded.filled.length > 0) {
    console.log(`Filled the permissions of seeded console roles: ${seeded.filled.join(", ")}`);
  }
  for (const failure of seeded.failed) {
    console.error(`Could not create the ${failure.name} role: ${failure.error}`);
  }

  const bootstrap = await bootstrapAdminUser({
    users: admin.resource("admin_users"),
    environment: process.env,
    mode: appMode,
    hashPassword: AdminForth.Utils.generatePasswordHash,
    generatePassword: () => generateBootstrapPassword((size) => randomBytes(size)),
  });
  const reveal = describeGeneratedCredential(bootstrap);
  if (reveal) {
    console.log(reveal);
  }

  await admin.bundleNow({
    hotReload: process.env.NODE_ENV === "development",
  });
  console.log("Bundling AdminForth SPA done.");

  admin.express.serve(app);
  admin.express.listen(port, () => {
    console.log(
      `\n⚡ AdminForth is available at http://localhost:${port}${CONSOLE_BASE_URL}\n`
    );
  });
}

if (isDirectRun) {
  void startAdminApp().catch((error: unknown) => {
    const message = error instanceof Error ? error.message : String(error);
    console.error(`AdminForth startup failed: ${message}`);
    process.exitCode = 1;
  });
}
