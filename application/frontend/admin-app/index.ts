// First: every NAME_FILE becomes NAME before any module reads the environment.
import "./secretFiles.js";
import express from "express";
import AdminForth, { AdminForthFilterOperators } from "adminforth";
import type { AdminForthConfigMenuItem } from "adminforth";
import type { CatalogSection, RoleStore } from "./permissions.js";
import usersResource from "./resources/adminuser.js";
import chainsResource from "./resources/chains.js";
import blockchainsResource from "./resources/blockchains.js";
import coinsResource from "./resources/coins.js";
import chainTransactionsResource from "./resources/chain_transactions.js";
import confirmationPolicyHeadsResource from "./resources/confirmation_policy_heads.js";
import walletsResource from "./resources/wallets.js";
import walletTransactionsResource from "./resources/wallet_transactions.js";
import paymentsResource from "./resources/payments.js";
import withdrawalsResource from "./resources/withdrawals.js";
import depositWalletsResource from "./resources/deposit_wallets.js";
import chainSyncCheckpointsResource from "./resources/chain_sync_checkpoints.js";
import reconciliationCasesResource from "./resources/outbound_reconciliation_cases.js";
import reorgCasesResource from "./resources/outbound_canonical_reorg_cases.js";
import depositGapsResource from "./resources/deposit_gaps.js";
import auditEventsResource from "./resources/audit_events.js";
import adminRolesResource, { setPermissionCatalog } from "./resources/admin_roles.js";
import agentSessionsResource from "./resources/agent_sessions.js";
import agentTurnsResource from "./resources/agent_turns.js";
import { assistantPlugins, closeAssistant, installAssistant, startAssistant } from "./assistant.js";
import { fileURLToPath } from "url";
import path from "path";
import { closeApiDocs } from "./api/closedRoutes.js";
import { initSecurityHeaders } from "./securityHeaders.js";
import { CONSOLE_STYLES } from "./theme.js";
import { initInternalApi } from "./api/fiatless.js";
import { initSweepsApi } from "./api/sweeps.js";
import { initNetworksApi } from "./api/networks.js";
import { initOverviewApi } from "./api/overview.js";
import { initWalletsApi } from "./api/wallets.js";
import { initCustomerAssetsApi } from "./api/customerAssets.js";
import { initBitcoinFlowApi } from "./api/bitcoinFlow.js";
import { initTreasuryIncidentsApi } from "./api/treasuryIncidents.js";
import { initTreasuryApi } from "./api/treasury.js";
import { initConsumedPayoutApi } from "./api/consumedPayout.js";
import { initFailPayoutApi } from "./api/failPayout.js";
import { initPayoutApprovalApi } from "./api/payoutApproval.js";
import { initDepositGapsApi } from "./api/depositGaps.js";
import { initPaymentArrivalsApi } from "./api/paymentArrivals.js";
import { initQuarantineApi } from "./api/quarantine.js";
import { initReceiveApi } from "./api/receive.js";
import { initHoldingsApi } from "./api/holdings.js";
import { initEvmFeesApi } from "./api/evmFees.js";
import { initTreasuryBindingApi } from "./api/treasuryBinding.js";
import { initWebhooksApi } from "./api/webhooks.js";
import { registerAssistantHomeTool } from "./api/assistantHome.js";
import { initLiveUpdates, liveTopicAuth, type LiveRelay } from "./api/live.js";
import { randomBytes } from "node:crypto";
import { bootstrapAdminUser, generateBootstrapPassword } from "./bootstrapAdmin.js";
import { readAdminRuntimeConfig, withoutJit } from "./runtimeAdmission.js";
import { checkDatabase } from "./databasePreflight.js";
import {
  catalogInputFromConfig,
  catalogOf,
  permissionResolvingHook,
  withMenuVisibility,
  withPermissionGates,
} from "./permissions.js";
import { BADGE_TOOLTIPS, casesBadge, networksBadge, payoutsBadge } from "./menuBadges.js";
import { consoleRoleStore, seedConsoleRoles, seedRoleGrants } from "./seedRoles.js";
import { PgKeyValueAdapter, SESSION_HOURS, clientIpHeaderOf, consoleSessionsPlugin } from "./sessionStore.js";
import { CONSOLE_BASE_URL } from "./custom/consoleUrl.js";
import { withTwoFactor } from "./twoFactor.js";
import { LoginLimit, loginLimitHooks } from "./loginLimit.js";
import { bundleConsole, pinSpaPackages } from "./spaBundle.js";

const isDirectRun = fileURLToPath(import.meta.url) === path.resolve(process.argv[1]);
// AdminForth imports this module to bundle the SPA; the placeholder URL is never used to connect.
const runtimeConfig = isDirectRun
  ? readAdminRuntimeConfig(process.env)
  : {
      databaseUrl: "postgresql://fiatless_admin@localhost/fiatless",
      mode: "testnet" as const,
    };
const appMode = runtimeConfig.mode;
// The image bundles both plugin sets (Dockerfile): CONSOLE_SPA=assistant bundles the assistant's with a key never sent.
const assistant = assistantPlugins(
  isDirectRun || process.env.CONSOLE_SPA !== "assistant" ? process.env : { ANTHROPIC_API_KEY: "bundle-only" },
);

// No mode in a page's meta: AdminForth bakes it into the SPA, which is one build for both modes (runtimeModeMeta).
const CONSOLE_PAGES: {
  path: string;
  component: { file: string; meta: { resourceId?: string; catalog?: CatalogSection[]; tab?: string } };
  meta?: { title: string };
}[] = [
  // Never path "/": AdminForth adds its own "/" redirect to the homepage, so a root customPage makes two routes.
  {
    path: "/overview",
    component: { file: "@@/Overview.vue", meta: {} },
    meta: { title: "Home" },
  },
  {
    path: "/rates",
    component: { file: "@@/Rates.vue", meta: {} },
    meta: { title: "Prices" },
  },
  // Door-gated (permissions.ts DOOR_GATED_PAGES): their routes hold the keys, so they add no page key.
  {
    path: "/receive",
    component: { file: "@@/Receive.vue", meta: {} },
    meta: { title: "Receive" },
  },
  {
    path: "/cases",
    component: { file: "@@/Cases.vue", meta: {} },
    meta: { title: "Cases" },
  },
  {
    path: "/webhooks",
    component: { file: "@@/Webhooks.vue", meta: {} },
    meta: { title: "Webhooks" },
  },
  {
    path: "/webhooks/deliveries",
    component: { file: "@@/WebhookDeliveries.vue", meta: {} },
    meta: { title: "Deliveries" },
  },
  {
    path: "/payout-approval",
    component: { file: "@@/PayoutApproval.vue", meta: {} },
    meta: { title: "Payout approval" },
  },
  ...[
    ["payments", "Payments", "Payments"],
    ["withdrawals", "Payouts", "Payouts"],
    ["wallet_transactions", "Transactions", "Transactions"],
    ["blockchains", "Blockchains", "Networks"],
    ["coins", "Coins", "Assets"],
    ["confirmation_policy_heads", "ConfirmationPolicies", "Confirmation Policies"],
    ["wallets", "Wallets", "Wallets"],
    ["deposit_wallets", "DepositWallets", "Customers"],
    ["audit_events", "AuditEvents", "Audit log"],
    ["admin_users", "Users", "Users"],
    ["admin_roles", "Roles", "Roles"],
  ].map(([resource, component, title]) => ({
    path: `/resource/${resource}`,
    component: { file: `@@/${component}.vue`, meta: {} },
    meta: { title },
  })),
  // The old case lists open their Cases tab.
  ...["outbound_reconciliation_cases", "outbound_canonical_reorg_cases"].map((resource) => ({
    path: `/resource/${resource}`,
    component: { file: "@@/Cases.vue", meta: { tab: "payouts" } },
    meta: { title: "Cases" },
  })),
  {
    path: "/resource/confirmation_policy_heads/show/:networkId",
    component: { file: "@@/ConfirmationPolicies.vue", meta: {} },
    meta: { title: "Confirmation Policy" },
  },
  {
    path: "/resource/withdrawals/show/:id",
    component: { file: "@@/WithdrawalDetail.vue", meta: {} },
    meta: { title: "Payout" },
  },
  // Under the resource's path: governed by its grants, so no page key; the door is custom:withdrawals.create.
  {
    path: "/resource/withdrawals/create",
    component: { file: "@@/NewPayout.vue", meta: {} },
    meta: { title: "New payout" },
  },
  {
    path: "/resource/payments/show/:id",
    component: { file: "@@/TransactionDetail.vue", meta: { resourceId: "payments" } },
    meta: { title: "Payment" },
  },
  {
    path: "/resource/wallet_transactions/show/:id",
    component: { file: "@@/TransactionDetail.vue", meta: { resourceId: "wallet_transactions" } },
    meta: { title: "Transaction" },
  },
  {
    path: "/resource/deposit_wallets/show/:id",
    component: { file: "@@/Customer.vue", meta: {} },
    meta: { title: "Customer" },
  },
  {
    path: "/resource/blockchains/show/:id",
    component: { file: "@@/NetworkDetail.vue", meta: {} },
    meta: { title: "Network" },
  },
];

const consoleResources = withPermissionGates([
  withTwoFactor(usersResource, appMode),
  adminRolesResource,
  chainsResource,
  blockchainsResource,
  coinsResource,
  chainTransactionsResource,
  confirmationPolicyHeadsResource,
  walletsResource,
  walletTransactionsResource(appMode),
  paymentsResource(appMode),
  withdrawalsResource,
  depositWalletsResource,
  chainSyncCheckpointsResource,
  reconciliationCasesResource,
  reorgCasesResource,
  depositGapsResource,
  auditEventsResource,
  agentSessionsResource,
  agentTurnsResource,
]);

for (const resource of consoleResources) {
  const options = resource.options ??= {};
  const injections = options.pageInjections ??= {};
  const show = injections.show ??= {};
  const before = show.beforeBreadcrumbs;
  show.beforeBreadcrumbs = [
    "@@/RecordHeading.vue",
    ...(Array.isArray(before) ? before : before ? [before] : []),
  ];
}

// Every entry must sit under a heading: the permission matrix groups by them, and an unheaded entry lands in "Other".
const CONSOLE_MENU: AdminForthConfigMenuItem[] = [
    { type: "heading", label: "Merchant" },
    // path only, never component: a menu component gets its own route and collides with the customPage.
    { label: "Home", icon: "hugeicons:home-01", path: "/overview", homepage: true },
    { label: "Receive", icon: "hugeicons:download-04", path: "/receive" },
    { label: "Payments", icon: "hugeicons:money-receive-square", resourceId: "payments" },
    {
      label: "Payouts",
      icon: "hugeicons:money-send-square",
      resourceId: "withdrawals",
      badge: payoutsBadge(),
      badgeTooltip: BADGE_TOOLTIPS.payouts,
    },
    { label: "Customers", icon: "hugeicons:user-group", resourceId: "deposit_wallets" },
    { type: "heading", label: "Blockchain" },
    {
      label: "Networks",
      icon: "hugeicons:blockchain-06",
      resourceId: "blockchains",
      badge: networksBadge(appMode),
      badgeTooltip: BADGE_TOOLTIPS.networks,
    },
    {
      label: "Transactions",
      icon: "hugeicons:checkmark-badge-01",
      resourceId: "wallet_transactions",
      // Pre-filtered to this deployment's network. Base-relative (RouterLink), and the value is JSON because ListView JSON.parses it.
      url: `/resource/wallet_transactions?filter__network_mode__eq=${encodeURIComponent(JSON.stringify(appMode))}`,
    },
    { label: "Assets", icon: "token:btc", resourceId: "coins" },
    { label: "Cases", icon: "hugeicons:check-list", path: "/cases", badge: casesBadge(), badgeTooltip: BADGE_TOOLTIPS.cases },
    { type: "heading", label: "System" },
    { label: "Audit log", icon: "hugeicons:note-01", resourceId: "audit_events" },
    { label: "Prices", icon: "hugeicons:chart-line-data-01", path: "/rates" },
    { label: "Webhooks", icon: "hugeicons:webhook", path: "/webhooks" },
    { label: "Payout approval", icon: "hugeicons:checkmark-circle-02", path: "/payout-approval" },
    { label: "Users", icon: "flowbite:user-solid", resourceId: "admin_users" },
    { label: "Roles", icon: "hugeicons:shield-key", resourceId: "admin_roles" },
];

// Resources with no sidebar entry still belong to a section of the permission matrix.
const UNLISTED_SECTIONS = {
  chains: "Blockchain",
  chain_transactions: "Blockchain",
  chain_sync_checkpoints: "Blockchain",
  confirmation_policy_heads: "Blockchain",
  wallets: "Blockchain",
  // Listed on the Cases page, not in the menu.
  outbound_reconciliation_cases: "Blockchain",
  outbound_canonical_reorg_cases: "Blockchain",
  deposit_gaps: "Blockchain",
  agent_sessions: "System",
  agent_turns: "System",
};

// Resolve the custom list route when navigating from the sidebar; an entry's own url (Transactions' mode) is kept.
for (const item of CONSOLE_MENU) {
  if (item.resourceId && CONSOLE_PAGES.some((page) => page.path === `/resource/${item.resourceId}`)) {
    item.url ??= `/resource/${item.resourceId}`;
  }
}

export const CONSOLE_CATALOG_INPUT = catalogInputFromConfig({
  resources: consoleResources,
  menu: CONSOLE_MENU,
  customization: { customPages: CONSOLE_PAGES },
  sections: UNLISTED_SECTIONS,
});
const permissionCatalog = catalogOf(CONSOLE_CATALOG_INPUT);
setPermissionCatalog(permissionCatalog);
for (const path of ["/resource/admin_users", "/resource/admin_roles"]) {
  CONSOLE_PAGES.find((page) => page.path === path)!.component.meta.catalog = permissionCatalog;
}

// Read on every request and every live subscription, never cached: a revoked grant stops at once.
function adminRoles(): RoleStore {
  return {
    get: (name: string) =>
      admin.resource("admin_roles").get([{ field: "name", operator: AdminForthFilterOperators.EQ, value: name }]),
  };
}

// Set once the database is discovered; a subscription before that has nothing to resync.
let liveRelay: LiveRelay | null = null;

const consoleSessions = new PgKeyValueAdapter(() => admin.resource("admin_users").dataConnector.client);

export const admin = new AdminForth({
  baseUrl: CONSOLE_BASE_URL,
  auth: {
    usersResourceId: "admin_users",
    usernameField: "email",
    passwordHashField: "password_hash",
    rememberMeDuration: `${SESSION_HOURS}h`,
    // Resolved per request onto adminUser, not dbUser: AdminForth strips undeclared dbUser keys before the browser sees them.
    adminUserAuthorize: [permissionResolvingHook(adminRoles)],
    websocketTopicAuth: liveTopicAuth(adminRoles, consoleSessions, (pk) => admin.getUserByPk(pk)),
    websocketSubscribed: (topic, adminUser) => liveRelay?.resync(topic, adminUser),
    clientIpHeader: clientIpHeaderOf(process.env),
    ...loginLimitHooks(new LoginLimit()),
  },
  customization: {
    // Shows the deployment mode before sign-in; it already travels in the unauthenticated /get_config.
    loginPageInjections: {
      panelHeader: { file: "@@/LoginMode.vue", meta: { mode: appMode } },
    },
    brandName: "Fiatless",
    title: "Fiatless",
    favicon: "@@/assets/favicon.svg",
    brandLogo: "@@/assets/logo-mark.svg",
    // No collapse toggle (C24): the S sidebar is always 240px, folding behind the Menu button below 640px.
    iconOnlySidebar: {
      enabled: false,
      expandedSidebarWidth: "240px",
      logo: "@@/assets/logo-mark.svg",
    },
    // Date and time formats match custom/consoleDate.ts, which formats the panels' own dates.
    datesFormat: "DD MMM YYYY",
    timeFormat: "HH:mm",
    showBrandNameInSidebar: true,
    emptyFieldPlaceholder: "-",
    customPages: CONSOLE_PAGES,
    globalInjections: {
      everyPageBottom: { file: "@@/SessionEvidence.vue" },
      header: [
        { file: "@@/ConsoleHeader.vue" },
        {
          file: "@@/ModeBadge.vue",
          meta: {
            mode: appMode,
          },
        },
      ],
    },
    styles: CONSOLE_STYLES,
    singleTheme: "dark",
    // App.vue picks the theme from localStorage (default light) before the config arrives, so force dark in <head>
    // and store it under App.vue's key (af_<brand slug>_theme). This <style> precedes Vite's stylesheet and loses
    // every tie to Tailwind: keep it to the page fill.
    customHeadItems: [
      {
        tagName: "script",
        attributes: {},
        innerCode: "document.documentElement.classList.add('dark');try{localStorage.setItem('af_fiatless_theme','dark')}catch{}",
      },
      { tagName: "style", attributes: {}, innerCode: "html,body{background:#0E1318}" },
    ],
    // Global CSS enters here: vue-uses.ts imports console.css, which AdminForth loads after Tailwind's utilities.
    vueUsesFile: "@@/vue-uses.ts",
    // Per checkout: the default, os.tmpdir()/adminforth/fiatless, is shared by every checkout on the host.
    spaBuildDir: fileURLToPath(new URL(".adminforth", import.meta.url)),
    // Where the image keeps this plugin set's SPA, built (Dockerfile); read-only at run time.
    spaServeDir: fileURLToPath(new URL(assistant.length > 0 ? ".spa/assistant" : ".spa/console", import.meta.url)),
  },
  dataSources: [
    {
      id: "maindb",
      url: withoutJit(runtimeConfig.databaseUrl),
    },
  ],
  resources: consoleResources,
  menu: withMenuVisibility(CONSOLE_MENU),
  globalPlugins: [consoleSessionsPlugin(consoleSessions, () => admin), ...assistant],
});
pinSpaPackages(admin);
installAssistant(admin, CONSOLE_CATALOG_INPUT);
if (assistant.length > 0) registerAssistantHomeTool(admin);
// AdminForth 4's "Delete checked" deletes every record whose hook passes and reports only the first refusal.
for (const resource of admin.config.resources) {
  resource.options.bulkActions = resource.options.bulkActions?.filter((action) => action.label !== "Delete checked");
}

async function startAdminApp(): Promise<void> {
  const app = express();
  initSecurityHeaders(app, admin);
  closeApiDocs(app, CONSOLE_BASE_URL);
  if (assistant.length === 0) closeAssistant(app, CONSOLE_BASE_URL);
  app.use(express.json());

  initInternalApi(app, admin);
  initSweepsApi(app, admin);
  initNetworksApi(app, admin);
  initOverviewApi(app, admin);
  initWalletsApi(app, admin);
  initCustomerAssetsApi(app, admin);
  initBitcoinFlowApi(app, admin, appMode);
  initTreasuryIncidentsApi(app, admin);
  initTreasuryApi(app, admin);
  initConsumedPayoutApi(app, admin);
  initFailPayoutApi(app, admin);
  initPayoutApprovalApi(app, admin);
  initDepositGapsApi(app, admin);
  initPaymentArrivalsApi(app, admin);
  initQuarantineApi(app, admin);
  initReceiveApi(app, admin);
  initHoldingsApi(app, admin);
  initEvmFeesApi(app, admin);
  initTreasuryBindingApi(app, admin);
  initWebhooksApi(app, admin);

  const port = 3500;

  await checkDatabase(withoutJit(runtimeConfig.databaseUrl));
  await admin.discoverDatabases();

  // Roles first: the bootstrap account's role is a foreign key. Seeded roles are created only if absent, never reconciled.
  const seeded = await seedConsoleRoles(consoleRoleStore(admin), seedRoleGrants(CONSOLE_CATALOG_INPUT));
  if (seeded.created.length > 0) {
    console.log(`Created console roles: ${seeded.created.join(", ")}`);
  }
  for (const failure of seeded.failed) {
    console.error(`Could not seed the ${failure.name} role: ${failure.error}`);
  }

  await bootstrapAdminUser({
    users: admin.resource("admin_users"),
    environment: process.env,
    hashPassword: AdminForth.Utils.generatePasswordHash,
    generatePassword: () => generateBootstrapPassword((size) => randomBytes(size)),
    // stdout is the container log, the only place a minted password is ever written.
    revealPassword: (text) => console.log(text),
  });

  await bundleConsole(admin, process.env);
  console.log("Bundling AdminForth SPA done.");

  admin.express.serve(app);
  startAssistant(admin);
  // Last, so a failed startup still exits: the listener holds a connection and retries forever.
  liveRelay = initLiveUpdates(admin);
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
