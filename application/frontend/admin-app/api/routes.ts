// Every console API module, started in one place: index.ts calls this, and permissions.test.ts starts the same list to
// check each route's keys. Each module registers its routes through route() (route.ts), never on the app itself.
import express from "express";
import AdminForth from "adminforth";
import type { AdminRuntimeMode } from "../runtimeAdmission.js";
import { initAssetsApi } from "./assets.js";
import { initBitcoinFlowApi } from "./bitcoinFlow.js";
import { initCatalogApi } from "./catalog.js";
import { initConsumedPayoutApi } from "./consumedPayout.js";
import { initConsoleDoorsApi } from "./consoleDoors.js";
import { initCustomerAssetsApi } from "./customerAssets.js";
import { initDepositGapsApi } from "./depositGaps.js";
import { initEvmFeesApi } from "./evmFees.js";
import { initFailPayoutApi } from "./failPayout.js";
import { initInternalApi } from "./fiatless.js";
import { initHoldingsApi } from "./holdings.js";
import { initNetworksApi } from "./networks.js";
import { initOverviewApi } from "./overview.js";
import { initPaymentArrivalsApi } from "./paymentArrivals.js";
import { initPayoutApprovalApi } from "./payoutApproval.js";
import { initQuarantineApi } from "./quarantine.js";
import { initReceiveApi } from "./receive.js";
import { initSweepsApi } from "./sweeps.js";
import { initTreasuryApi } from "./treasury.js";
import { initTreasuryBindingApi } from "./treasuryBinding.js";
import { initTreasuryIncidentsApi } from "./treasuryIncidents.js";
import { initWalletsApi } from "./wallets.js";
import { initWebhooksApi } from "./webhooks.js";
import { initWithdrawalsApi } from "./withdrawals.js";

export function initConsoleApi(app: express.Application, admin: AdminForth, mode: AdminRuntimeMode): void {
  initInternalApi(app, admin);
  initWithdrawalsApi(app, admin, mode);
  initAssetsApi(app, admin, mode);
  initCatalogApi(app, admin, mode);
  initSweepsApi(app, admin);
  initNetworksApi(app, admin);
  initOverviewApi(app, admin, mode);
  initWalletsApi(app, admin);
  initCustomerAssetsApi(app, admin);
  initBitcoinFlowApi(app, admin, mode);
  initTreasuryIncidentsApi(app, admin);
  initTreasuryApi(app, admin);
  initConsumedPayoutApi(app, admin);
  initFailPayoutApi(app, admin);
  initConsoleDoorsApi(app, admin);
  initPayoutApprovalApi(app, admin);
  initDepositGapsApi(app, admin);
  initPaymentArrivalsApi(app, admin);
  initQuarantineApi(app, admin);
  initReceiveApi(app, admin, mode);
  initHoldingsApi(app, admin);
  initEvmFeesApi(app, admin);
  initTreasuryBindingApi(app, admin);
  initWebhooksApi(app, admin);
}
