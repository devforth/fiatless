import express from "express";
import AdminForth from "adminforth";
import usersResource from "./resources/adminuser.js";
import chainsResource from "./resources/chains.js";
import blockchainsResource from "./resources/blockchains.js";
import coinsResource from "./resources/coins.js";
import tokensResource from "./resources/tokens.js";
import transactionsResource from "./resources/transactions.js";
import chainTransactionsResource from "./resources/chain_transactions.js";
import confirmationPolicyHeadsResource from "./resources/confirmation_policy_heads.js";
import sweepingSessionsResource from "./resources/sweeping_sessions.js";
import sweepsResource from "./resources/sweeps.js";
import walletsResource from "./resources/wallets.js";
import walletMetaResource from "./resources/wallet_meta.js";
import withdrawalsResource from "./resources/withdrawals.js";
import depositWalletsResource from "./resources/deposit_wallets.js";
import chainSyncCheckpointsResource from "./resources/chain_sync_checkpoints.js";
import reconciliationCasesResource from "./resources/outbound_reconciliation_cases.js";
import reorgCasesResource from "./resources/outbound_canonical_reorg_cases.js";
import auditEventsResource from "./resources/audit_events.js";
import { fileURLToPath } from "url";
import path from "path";
import { initInternalApi } from "./api/fiatless.js";
import { initSweepingFlowApi } from "./api/sweepingFlow.js";
import { randomBytes } from "node:crypto";
import {
  bootstrapAdminUser,
  describeGeneratedCredential,
  generateBootstrapPassword,
} from "./bootstrapAdmin.js";
import { readAdminRuntimeConfig } from "./runtimeAdmission.js";

const ADMIN_BASE_URL = "/admin";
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
  baseUrl: ADMIN_BASE_URL,
  auth: {
    usersResourceId: "admin_users",
    usernameField: "email",
    passwordHashField: "password_hash",
    // 30 days for the console that administers a money system meant a stolen
    // laptop stayed signed in for a month. 12 hours is one shift: long enough
    // that an operator working an incident is not logged out mid-repair, short
    // enough that a session does not outlive the person's access to it.
    rememberMeDuration: "12h",
    loginBackgroundImage: "@@/assets/login-background.png",
  },
  customization: {
    brandName: "Fiatless",
    title: "Fiatless",
    favicon: "@@/assets/favicon.png",
    brandLogo: "@@/assets/logo.svg",
    datesFormat: "DD MMM",
    timeFormat: "HH:mm a",
    showBrandNameInSidebar: true,
    emptyFieldPlaceholder: "-",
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
  // No wallet_sync_cursors resource here: internal/walletsync (the engine that
  // wrote it) was deleted, and the table has had no writer since -- Task 13
  // removed this resource and the Go repository rather than leave the console
  // presenting a screen for a table that can never receive a row. The table
  // itself is intentionally left in place: nothing reads or writes it, so it
  // costs nothing, and a clean drop needs a version-10 migration (CHECKSUMS.txt
  // entry, lock ordering, a down that faithfully recreates 14 columns) that
  // isn't worth writing on its own. Drop it as a one-line addition whenever the
  // next migration is written anyway.
  resources: [
    usersResource,
    chainsResource,
    blockchainsResource,
    coinsResource,
    tokensResource,
    transactionsResource,
    chainTransactionsResource,
    confirmationPolicyHeadsResource,
    sweepingSessionsResource,
    sweepsResource,
    walletsResource,
    walletMetaResource,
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
    {
      label: "Coins",
      icon: "token:btc",
      resourceId: "coins",
    },
    {
      label: "Transactions",
      icon: "hugeicons:bitcoin-transaction",
      resourceId: "transactions",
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
      label: "Sweeping Sessions",
      icon: "tdesign:swap",
      resourceId: "sweeping_sessions",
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
  initSweepingFlowApi(admin);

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
      `\n⚡ AdminForth is available at http://localhost:${port}${ADMIN_BASE_URL}\n`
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
