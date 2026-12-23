// First: every NAME_FILE becomes NAME before any module reads the environment.
import "./secretFiles.js";
import express from "express";
import AdminForth, { AdminForthFilterOperators, afLogger, dbLogger, logger } from "adminforth";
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
import mcpConnectionsResource from "./resources/mcp_connections.js";
import { assistantFence, assistantPlugins, closeAssistant, installAssistant, startAssistant } from "./assistant.js";
import {
  MCP_SETTINGS_PAGE,
  auditReusedTokens,
  clientFence,
  connectionsByUuid,
  expireConnections,
  fenceMcp,
  mcpPlugin,
  readOnlySignIns,
  spendCodesOnce,
  startMcpExpiry,
} from "./mcp.js";
import type { ConsoleAuditSink } from "./consoleAudit.js";
import { fileURLToPath } from "url";
import path from "path";
import { closeApiDocs } from "./api/closedRoutes.js";
import { initSecurityHeaders } from "./securityHeaders.js";
import { CONSOLE_STYLES } from "./theme.js";
import { useBackend } from "./api/fiatless.js";
import { initConsoleApi } from "./api/routes.js";
import { sameOriginWrites } from "./api/route.js";
import { auditSources, guardWithAudit, throughTrustedProxy, trustedProxiesOf } from "./consoleAudit.js";
import { registerAssistantHomeTool } from "./api/assistantHome.js";
import { capAnonymousSockets, initLiveUpdates, liveTopicAuth, type LiveRelay } from "./api/live.js";
import { randomBytes } from "node:crypto";
import { inspect } from "node:util";
import { DROP_EXPIRED_FIRST_SQL, bootstrapAdminUser, generateBootstrapPassword } from "./bootstrapAdmin.js";
import {
  CONSOLE_PORT,
  DEFAULT_DOCS_URL,
  DEFAULT_PUBLIC_ORIGIN,
  DEVELOPMENT_BACKEND_URL,
  publicOriginOf,
  readAdminRuntimeConfig,
  withoutJit,
} from "./runtimeAdmission.js";
import { checkDatabase } from "./databasePreflight.js";
import {
  catalogInputFromConfig,
  catalogOf,
  gateBeforeLookup,
  permissionResolvingHook,
  withMenuVisibility,
  withPermissionGates,
} from "./permissions.js";
import { BADGE_TOOLTIPS, casesBadge, networksBadge, payoutsBadge } from "./menuBadges.js";
import { consoleRoleStore, seedConsoleRoles, seedRoleGrants } from "./seedRoles.js";
import { PgKeyValueAdapter, SESSION_HOURS, clientIpHeaderOf, consoleSessionsPlugin } from "./sessionStore.js";
import { CONSOLE_BASE_URL } from "../custom/shared/consoleUrl.js";
import { withTwoFactor } from "./twoFactor.js";
import { LoginLimit, loginLimitHooks } from "./loginLimit.js";
import { escapeLogs, logSafe, reasonOf } from "./logSafe.js";
import { bundleConsole } from "./spaBundle.js";

escapeLogs([logger, afLogger, dbLogger]);
const isDirectRun = fileURLToPath(import.meta.url) === path.resolve(process.argv[1]);
// AdminForth imports this module to bundle the SPA; the placeholder URL and backend are never used to connect.
const runtimeConfig = isDirectRun
  ? readAdminRuntimeConfig(process.env)
  : {
      databaseUrl: "postgresql://fiatless_admin@localhost/fiatless",
      mode: "testnet" as const,
      backend: { url: DEVELOPMENT_BACKEND_URL, key: "" },
      port: CONSOLE_PORT,
      docsUrl: DEFAULT_DOCS_URL,
      publicOrigin: publicOriginOf(process.env.CONSOLE_PUBLIC_ORIGIN?.trim() || DEFAULT_PUBLIC_ORIGIN),
    };
const appMode = runtimeConfig.mode;
// One reader of the terminator's header: AdminForth's sign-in limits and every audit row's source.
const clientIpHeader = clientIpHeaderOf(process.env);
// The peers that header is believed from; anyone else is its own address.
const trustedProxies = trustedProxiesOf(process.env);
// The image bundles both plugin sets (Dockerfile): CONSOLE_SPA=assistant bundles the assistant's with a key never sent.
const assistant = assistantPlugins(
  isDirectRun || process.env.CONSOLE_SPA !== "assistant" ? process.env : { ANTHROPIC_API_KEY: "bundle-only" },
);
// The operator's own AI clients, and the assistant's tools when it runs.
const mcp = mcpPlugin(runtimeConfig.publicOrigin);

// No mode in a page's meta: AdminForth bakes it into the SPA, which is one build for both modes (runtimeModeMeta).
const CONSOLE_PAGES: {
  path: string;
  component: { file: string; meta: { resourceId?: string; catalog?: CatalogSection[]; tab?: string } };
  meta?: { title: string };
}[] = [
  // Never path "/": AdminForth adds its own "/" redirect to the homepage, so a root customPage makes two routes.
  {
    path: "/overview",
    component: { file: "@@/pages/Overview.vue", meta: {} },
    meta: { title: "Home" },
  },
  {
    path: "/rates",
    component: { file: "@@/pages/Rates.vue", meta: {} },
    meta: { title: "Prices" },
  },
  // Door-gated (permissions.ts DOOR_GATED_PAGES): their routes hold the keys, so they add no page key.
  {
    path: "/receive",
    component: { file: "@@/pages/Receive.vue", meta: {} },
    meta: { title: "Receive" },
  },
  {
    path: "/cases",
    component: { file: "@@/pages/Cases.vue", meta: {} },
    meta: { title: "Cases" },
  },
  {
    path: "/webhooks",
    component: { file: "@@/pages/Webhooks.vue", meta: {} },
    meta: { title: "Webhooks" },
  },
  {
    path: "/webhooks/deliveries",
    component: { file: "@@/pages/WebhookDeliveries.vue", meta: {} },
    meta: { title: "Deliveries" },
  },
  {
    path: "/payout-approval",
    component: { file: "@@/pages/PayoutApproval.vue", meta: {} },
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
    component: { file: `@@/pages/${component}.vue`, meta: {} },
    meta: { title },
  })),
  // The old case lists open their Cases tab.
  ...["outbound_reconciliation_cases", "outbound_canonical_reorg_cases"].map((resource) => ({
    path: `/resource/${resource}`,
    component: { file: "@@/pages/Cases.vue", meta: { tab: "outgoing" } },
    meta: { title: "Cases" },
  })),
  {
    path: "/resource/confirmation_policy_heads/show/:networkId",
    component: { file: "@@/pages/ConfirmationPolicies.vue", meta: {} },
    meta: { title: "Confirmation Policy" },
  },
  {
    path: "/resource/withdrawals/show/:id",
    component: { file: "@@/pages/WithdrawalDetail.vue", meta: {} },
    meta: { title: "Payout" },
  },
  // Under the resource's path: governed by its grants, so no page key; the door is custom:withdrawals.create.
  {
    path: "/resource/withdrawals/create",
    component: { file: "@@/pages/NewPayout.vue", meta: {} },
    meta: { title: "New payout" },
  },
  {
    path: "/resource/payments/show/:id",
    component: { file: "@@/pages/TransactionDetail.vue", meta: { resourceId: "payments" } },
    meta: { title: "Payment" },
  },
  {
    path: "/resource/wallet_transactions/show/:id",
    component: { file: "@@/pages/TransactionDetail.vue", meta: { resourceId: "wallet_transactions" } },
    meta: { title: "Transaction" },
  },
  {
    path: "/resource/deposit_wallets/show/:id",
    component: { file: "@@/pages/Customer.vue", meta: {} },
    meta: { title: "Customer" },
  },
  {
    path: "/resource/blockchains/show/:id",
    component: { file: "@@/pages/NetworkDetail.vue", meta: {} },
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
  mcpConnectionsResource,
]);

for (const resource of consoleResources) {
  const options = (resource.options ??= {});
  const injections = (options.pageInjections ??= {});
  const show = (injections.show ??= {});
  const before = show.beforeBreadcrumbs;
  show.beforeBreadcrumbs = [
    "@@/components/RecordHeading.vue",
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
  {
    label: "Cases",
    icon: "hugeicons:check-list",
    path: "/cases",
    badge: casesBadge(),
    badgeTooltip: BADGE_TOOLTIPS.cases,
  },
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

export const admin: AdminForth = new AdminForth({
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
    clientIpHeader,
    ...loginLimitHooks(new LoginLimit()),
    userMenuSettingsPages: [MCP_SETTINGS_PAGE],
  },
  customization: {
    // Shows the deployment mode before sign-in; it already travels in the unauthenticated /get_config.
    // The docs base reaches every page the same way (deploymentMode.ts runtimeDocsUrl).
    loginPageInjections: {
      panelHeader: { file: "@@/components/LoginMode.vue", meta: { mode: appMode, docs: runtimeConfig.docsUrl } },
    },
    brandName: "Fiatless",
    title: "Fiatless",
    favicon: "@@/assets/favicon.svg",
    brandLogo: "@@/assets/logo-mark.svg",
    // No collapse toggle: the sidebar is always 240px, folding behind the Menu button below 640px.
    iconOnlySidebar: {
      enabled: false,
      expandedSidebarWidth: "240px",
      logo: "@@/assets/logo-mark.svg",
    },
    // Date and time formats match custom/shared/consoleDate.ts, which formats the panels' own dates.
    datesFormat: "DD MMM YYYY",
    timeFormat: "HH:mm",
    showBrandNameInSidebar: true,
    emptyFieldPlaceholder: "-",
    customPages: CONSOLE_PAGES,
    globalInjections: {
      everyPageBottom: { file: "@@/components/SessionEvidence.vue" },
      sidebar: { file: "@@/components/ConsoleVersion.vue", meta: { version: process.env.FIATLESS_VERSION?.trim() } },
      header: [
        { file: "@@/components/ConsoleHeader.vue" },
        {
          file: "@@/components/ModeBadge.vue",
          meta: {
            mode: appMode,
          },
        },
      ],
    },
    styles: CONSOLE_STYLES,
    // AdminForth's index.html sets the dark class from this before the SPA loads.
    singleTheme: "dark",
    // The page fill until the stylesheet loads. It precedes Vite's stylesheet and loses every tie to Tailwind.
    customHeadItems: [{ tagName: "style", attributes: {}, innerCode: "html,body{background:#0E1318}" }],
    // Global CSS enters here: vue-uses.ts imports console.css, which AdminForth loads after Tailwind's utilities.
    vueUsesFile: "@@/vue-uses.ts",
    // Beside src/, not the working directory's ./custom: adminforth bundle runs from src/.
    customComponentsDir: fileURLToPath(new URL("../custom", import.meta.url)),
    // Per checkout: the default, os.tmpdir()/adminforth/fiatless, is shared by every checkout on the host.
    spaBuildDir: fileURLToPath(new URL("../.adminforth", import.meta.url)),
    // Where the image keeps this plugin set's SPA, built (Dockerfile); read-only at run time.
    spaServeDir: fileURLToPath(
      new URL(assistant.length > 0 ? "../.spa/assistant" : "../.spa/console", import.meta.url),
    ),
  },
  dataSources: [
    {
      id: "maindb",
      url: withoutJit(runtimeConfig.databaseUrl),
    },
  ],
  resources: consoleResources,
  menu: withMenuVisibility(CONSOLE_MENU),
  globalPlugins: [consoleSessionsPlugin(consoleSessions, () => admin), mcp, ...assistant],
});
const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;
// AdminForth believes forwarding headers from any peer: only a request through a trusted proxy keeps them.
const clientIpOf = admin.auth.getClientIp.bind(admin.auth);
admin.auth.getClientIp = (headers) => clientIpOf(throughTrustedProxy() ? headers : {});
fenceMcp(mcp, { inProcess: assistantFence(auditEvents), client: clientFence(auditEvents) });
readOnlySignIns(mcp);
const connections = () => admin.resource("mcp_connections").dataConnector.client;
expireConnections(mcp, connections);
connectionsByUuid(mcp);
spendCodesOnce(mcp, connections);
auditReusedTokens(mcp, auditEvents);
gateBeforeLookup(admin);
// A request's body is refused on its first fault: listing each of 45,000 held the console for 8 seconds.
(admin.openApi as unknown as { ajv: { opts: { allErrors: boolean } } }).ajv.opts.allErrors = false;
capAnonymousSockets(admin.websocket);
installAssistant(admin, CONSOLE_CATALOG_INPUT);
if (assistant.length > 0) registerAssistantHomeTool(admin);
// AdminForth 4's "Delete checked" deletes every record whose hook passes and reports only the first refusal.
for (const resource of admin.config.resources) {
  resource.options.bulkActions = resource.options.bulkActions?.filter((action) => action.label !== "Delete checked");
}

// A parse error carries the raw body, and Express's final handler prints it to the log as sent, control characters too.
export function parseJsonBodies(app: express.Express): void {
  app.use(
    express.json(),
    (error: unknown, _req: express.Request, res: express.Response, next: express.NextFunction) => {
      const type = (error as { type?: unknown } | null)?.type;
      if (type === "entity.parse.failed") res.status(400).json({ error: "The request body is not valid JSON." });
      else if (type === "entity.too.large") res.status(413).json({ error: "The request body is too large." });
      else next(error);
    },
  );
}

// PostgreSQL's refusals of a value a request sent: no uuid, no date, a date past its range, a year of five digits.
const UNREADABLE: ReadonlySet<unknown> = new Set(["22P02", "22007", "22008", "22009"]);

// After every route: Express's own handler prints an error as thrown, and a driver's error quotes the value it refused.
export function answerFailures(app: express.Express): void {
  app.use((error: unknown, req: express.Request, res: express.Response, _next: express.NextFunction) => {
    const thrown = error instanceof Error ? (error.stack ?? error.message) : error;
    console.error(`request failed: ${logSafe(inspect(thrown, { breakLength: Infinity }))}`);
    const { status: asked, code } = (error ?? {}) as { status?: unknown; code?: unknown };
    const status = Number(asked);
    if (res.headersSent) req.socket.destroy();
    else if (UNREADABLE.has(code)) {
      res.status(400).json({ error: "A value in the request is not the id or the date it should be." });
    } else res.status(status >= 400 && status < 600 ? status : 500).json({ error: "The request failed." });
  });
}

// The console's own routes, ahead of AdminForth's (admin.express.serve); publicRoutes.test.ts serves both.
export function routeConsole(app: express.Express): void {
  initSecurityHeaders(app, admin);
  closeApiDocs(app, CONSOLE_BASE_URL);
  if (assistant.length === 0) closeAssistant(app, CONSOLE_BASE_URL);
  // Before every route and AdminForth's own: each audit row written while a request runs names where it came from.
  app.use(auditSources(clientIpHeader, trustedProxies));
  sameOriginWrites(app);
  parseJsonBodies(app);
  initConsoleApi(app, admin, appMode);
}

async function startAdminApp(): Promise<void> {
  const app = express();
  useBackend(runtimeConfig.backend);
  routeConsole(app);

  const port = runtimeConfig.port;

  await checkDatabase(withoutJit(runtimeConfig.databaseUrl));
  await admin.discoverDatabases();

  // Roles first: the bootstrap account's role is a foreign key. Seeded roles are created only if absent, never reconciled.
  const seeded = await seedConsoleRoles(consoleRoleStore(admin), seedRoleGrants(CONSOLE_CATALOG_INPUT));
  if (seeded.created.length > 0) {
    console.log(`Created console roles: ${seeded.created.join(", ")}`);
  }
  for (const failure of seeded.failed) {
    console.error(`Could not seed the ${failure.name} role: ${logSafe(failure.error)}`);
  }

  const accounts = admin.resource("admin_users");
  await bootstrapAdminUser({
    users: {
      count: () => accounts.count(),
      create: (record) => accounts.create(record),
      dropExpiredFirst: async () => {
        const dropped = (await accounts.dataConnector.client.query(DROP_EXPIRED_FIRST_SQL, [])).rows.length > 0;
        if (dropped)
          console.log("The first console password expired unused: its account is made again with a new one.");
        return dropped;
      },
      audit: (entry) => guardWithAudit(auditEvents(), entry),
    },
    environment: process.env,
    hashPassword: AdminForth.Utils.generatePasswordHash,
    generatePassword: () => generateBootstrapPassword((size) => randomBytes(size)),
    // stdout is the container log, the only place a minted password is ever written.
    revealPassword: (text) => console.log(text),
  });

  await bundleConsole(admin, process.env);
  console.log("Bundling AdminForth SPA done.");

  admin.express.serve(app);
  answerFailures(app);
  startAssistant(admin);
  startMcpExpiry(connections);
  // Last, so a failed startup still exits: the listener holds a connection and retries forever.
  liveRelay = initLiveUpdates(admin);
  admin.express.listen(port, () => {
    console.log(`\n⚡ AdminForth is available at http://localhost:${port}${CONSOLE_BASE_URL}\n`);
  });
}

if (isDirectRun) {
  void startAdminApp().catch((error: unknown) => {
    console.error(`AdminForth startup failed: ${reasonOf(error)}`);
    process.exitCode = 1;
  });
}
