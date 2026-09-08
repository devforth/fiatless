import express from "express";
import AdminForth from "adminforth";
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
    customPages: [
      {
        path: "/rates",
        component: { file: "@@/Rates.vue", meta: { mode: appMode } },
      },
    ],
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
  resources: [
    usersResource,
    chainsResource,
    blockchainsResource,
    coinsResource,
    tokensResource,
    chainTransactionsResource,
    confirmationPolicyHeadsResource,
    walletsResource,
    walletTransactionsResource,
    withdrawalsResource,
    depositWalletsResource,
    chainSyncCheckpointsResource,
    reconciliationCasesResource,
    reorgCasesResource,
    auditEventsResource,
  ],
  menu: [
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
    {
      label: "Confirmations",
      icon: "hugeicons:checkmark-badge-01",
      resourceId: "chain_transactions",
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
  ],
});

async function startAdminApp(): Promise<void> {
  const app = express();
  app.use(express.json());

  initInternalApi(app, admin);
  initSweepsApi(app, admin);

  const port = 3500;

  await admin.discoverDatabases();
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
