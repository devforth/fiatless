import express from "express";
import AdminForth from "adminforth";
import usersResource from "./resources/adminuser.js";
import chainsResource from "./resources/chains.js";
import blockchainsResource from "./resources/blockchains.js";
import coinsResource from "./resources/coins.js";
import tokensResource from "./resources/tokens.js";
import transactionsResource from "./resources/transactions.js";
import sweepingSessionsResource from "./resources/sweeping_sessions.js";
import sweepsResource from "./resources/sweeps.js";
import walletsResource from "./resources/wallets.js";
import walletMetaResource from "./resources/wallet_meta.js";
import walletSyncCursorsResource from "./resources/wallet_sync_cursors.js";
import { fileURLToPath } from "url";
import path from "path";
import { initInternalApi } from "./api/fiatless.js";
import { initSweepingFlowApi } from "./api/sweepingFlow.js";
import { initSweepingApi } from "./api/sweeping.js";

const ADMIN_BASE_URL = "/admin";
const appMode =
  process.env.MODE?.toLowerCase() === "mainnet" ? "mainnet" : "testnet";

export const admin = new AdminForth({
  baseUrl: ADMIN_BASE_URL,
  auth: {
    usersResourceId: "admin_users",
    usernameField: "email",
    passwordHashField: "password_hash",
    rememberMeDuration: "30d",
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
      url: `${process.env.DATABASE_URL}`,
    },
  ],
  resources: [
    usersResource,
    chainsResource,
    blockchainsResource,
    coinsResource,
    tokensResource,
    transactionsResource,
    sweepingSessionsResource,
    sweepsResource,
    walletsResource,
    walletMetaResource,
    walletSyncCursorsResource,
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
      label: "Wallet Sync",
      icon: "hugeicons:refresh",
      resourceId: "wallet_sync_cursors",
    },
    { type: "heading", label: "SYSTEM" },
    {
      label: "Users",
      icon: "flowbite:user-solid",
      resourceId: "admin_users",
    },
  ],
});

if (fileURLToPath(import.meta.url) === path.resolve(process.argv[1])) {
  const app = express();
  app.use(express.json());

  initInternalApi(app, admin);
  initSweepingFlowApi(admin);
  initSweepingApi(admin);

  const port = 3500;

  admin
    .bundleNow({ hotReload: process.env.NODE_ENV === "development" })
    .then(() => {
      console.log("Bundling AdminForth SPA done.");
    });

  admin.express.serve(app);

  admin.discoverDatabases().then(async () => {
    if ((await admin.resource("admin_users").count()) === 0) {
      const email = "adminforth";
      const password = "adminforth";
      await admin.resource("admin_users").create({
        email,
        password_hash: await AdminForth.Utils.generatePasswordHash(password),
        role: "superadmin",
      });
    }
  });

  admin.express.listen(port, () => {
    console.log(
      `\n⚡ AdminForth is available at http://localhost:${port}${ADMIN_BASE_URL}\n`
    );
  });
}
