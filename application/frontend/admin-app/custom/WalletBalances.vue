<template>
  <div class="mt-4 rounded-lg border border-gray-200 bg-white p-4 dark:border-gray-700 dark:bg-gray-900">
    <div class="mb-3 flex items-baseline justify-between gap-3">
      <h3 class="text-base font-semibold text-gray-900 dark:text-gray-100">Balances</h3>
      <span
        v-if="balances.length"
        class="text-xs text-gray-500 dark:text-gray-400"
      >
        {{ balances.length }} {{ balances.length === 1 ? "asset" : "assets" }}
      </span>
    </div>

    <div v-if="loading" class="space-y-3" aria-busy="true">
      <div v-for="n in 2" :key="n" class="flex items-center gap-3">
        <Skeleton type="avatar" class="h-9 w-9" />
        <Skeleton type="input" class="h-9 flex-1" />
      </div>
    </div>

    <p
      v-else-if="error"
      class="rounded border border-red-300 bg-red-50 px-3 py-2 text-sm text-red-800 dark:border-red-700 dark:bg-red-900 dark:text-red-100"
      role="alert"
    >
      {{ error }}
    </p>

    <p v-else-if="!balances.length" class="text-sm text-gray-500 dark:text-gray-400">
      No balances yet — this wallet has never been credited on any chain.
    </p>

    <ul v-else class="divide-y divide-gray-100 dark:divide-gray-800">
      <li v-for="asset in balances" :key="`${asset.chain_asset_id || asset.symbol}-${asset.asset_key}`" class="flex items-center gap-3 py-3">
        <img
          v-if="logoOf(asset)"
          :src="logoOf(asset)"
          :alt="`${asset.symbol} logo`"
          class="h-9 w-9 shrink-0 object-contain"
        />
        <div
          v-else
          class="flex h-9 w-9 shrink-0 items-center justify-center rounded-full bg-gray-100 text-sm font-semibold text-gray-700 ring-1 ring-gray-200 dark:bg-gray-800 dark:text-gray-200 dark:ring-gray-700"
          aria-hidden="true"
        >
          {{ initialOf(asset) }}
        </div>

        <div class="min-w-0 flex-1">
          <div class="flex items-center gap-2">
            <span class="truncate font-medium text-gray-900 dark:text-gray-100">{{ asset.symbol }}</span>
            <span class="truncate text-sm text-gray-500 dark:text-gray-400">{{ asset.asset_name }}</span>
          </div>
          <div class="mt-0.5 truncate text-xs text-gray-400 dark:text-gray-500">
            {{ asset.standard }}
            <span aria-hidden="true"> · </span>
            <a
              v-if="transactionsHref(asset)"
              :href="transactionsHref(asset)"
              class="text-blue-700 underline decoration-dotted underline-offset-2 hover:decoration-solid dark:text-blue-400"
            >{{ transactionLabel(asset) }}</a>
            <template v-else>{{ transactionLabel(asset) }}</template>
            <template v-if="activityAt(asset)">
              <span aria-hidden="true"> · </span>last activity {{ activityAt(asset) }}
            </template>
          </div>
        </div>

        <div class="shrink-0 text-right">
          <div
            class="text-lg font-semibold tabular-nums text-gray-900 dark:text-gray-100"
            :title="confirmed(asset).exact"
          >
            {{ confirmed(asset).text }}<span v-if="confirmed(asset).truncated" aria-hidden="true">…</span>
            <span class="ml-1 text-xs font-normal text-gray-500 dark:text-gray-400">{{ asset.symbol }}</span>
          </div>
          <div
            v-if="hasPending(asset)"
            class="mt-0.5 text-xs font-medium tabular-nums text-amber-700 dark:text-amber-300"
            :title="pending(asset).exact"
          >
            {{ pending(asset).text }}<span v-if="pending(asset).truncated" aria-hidden="true">…</span> pending
          </div>
        </div>
      </li>
    </ul>
  </div>
</template>

<script setup lang="ts">
import { onMounted, ref } from "vue";
import { Skeleton } from "@/afcl";

import { chainLogoSrc } from "./chainLogo";
import { formatConsoleDateTime } from "./consoleDate";
import { walletTransactionsHref } from "./consoleUrl";
import { formatAssetAmount, isNonZeroExactDecimal } from "./exactDecimal";

// One row of public.wallet_asset_balances. Every amount is a string on purpose:
// no balance is ever a JavaScript number, from the SQL cast to this template.
type AssetBalance = {
  chain_asset_id?: string;
  asset_key: string;
  standard: string;
  decimals: number;
  symbol: string;
  asset_name: string;
  logo_url: string | null;
  confirmed_amount: string;
  pending_amount: string;
  transaction_count: string;
  /** Newest block time, not the confirmation worker's stamp. NULL is normal. */
  last_activity_at: string | null;
};

const props = defineProps<{
  record: Record<string, any>;
  resource?: unknown;
  adminUser?: unknown;
  meta?: unknown;
}>();

const balances = ref<AssetBalance[]>([]);
const loading = ref(true);
const error = ref("");

const logoOf = (asset: AssetBalance) => chainLogoSrc(asset.logo_url);
const initialOf = (asset: AssetBalance) => String(asset.symbol || "?").charAt(0).toUpperCase();
const confirmed = (asset: AssetBalance) => formatAssetAmount(asset.confirmed_amount);
const pending = (asset: AssetBalance) => formatAssetAmount(asset.pending_amount);
const hasPending = (asset: AssetBalance) => isNonZeroExactDecimal(asset.pending_amount);
const activityAt = (asset: AssetBalance) => formatConsoleDateTime(asset.last_activity_at);
const transactionLabel = (asset: AssetBalance) =>
  `${asset.transaction_count} ${asset.transaction_count === "1" ? "transaction" : "transactions"}`;
// Without a chain_asset_id there is nothing to filter the list by, so the count
// stays plain text rather than becoming a link to every wallet's history.
const transactionsHref = (asset: AssetBalance) =>
  asset.chain_asset_id ? walletTransactionsHref(String(props.record?.id), asset.chain_asset_id) : "";

onMounted(async () => {
  const walletId = props.record?.id;
  if (!walletId) {
    loading.value = false;
    error.value = "This record has no wallet id.";
    return;
  }
  try {
    const response = await fetch(
      `/admin/api/wallets/${encodeURIComponent(String(walletId))}/balances`,
    );
    if (!response.ok) {
      // A failed read must not look like an empty wallet.
      const body = await response.json().catch(() => ({}));
      error.value = body?.error || `Could not load balances (${response.status}).`;
      return;
    }
    const body = await response.json();
    balances.value = Array.isArray(body?.balances) ? body.balances : [];
  } catch {
    error.value = "Could not load balances.";
  } finally {
    loading.value = false;
  }
});
</script>
