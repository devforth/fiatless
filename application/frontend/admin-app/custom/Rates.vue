<template>
  <section class="space-y-6 p-6 text-gray-900 dark:text-gray-100" :aria-busy="loading">
    <div class="flex flex-wrap items-start justify-between gap-3">
      <div>
        <h1 class="text-2xl font-semibold">USD reference rates</h1>
        <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">
          Market reference prices. These do not lock a payment price or change crypto balances.
        </p>
      </div>
      <button type="button" class="rounded border border-gray-300 px-4 py-2 text-sm disabled:opacity-50 dark:border-gray-600" :disabled="loading" @click="refresh">
        {{ loading ? "Refreshing…" : "Refresh" }}
      </button>
    </div>

    <p v-if="testnet" class="rounded border border-amber-300 bg-amber-50 p-3 text-sm text-amber-900 dark:border-amber-700 dark:bg-amber-950 dark:text-amber-200">
      Testnet simulation: these are mainnet market references. Testnet coins have no redeemable USD value.
    </p>
    <p v-if="error" role="alert" class="rounded border border-red-300 p-3 text-sm text-red-700 dark:text-red-300">
      {{ error }}<span v-if="snapshot"> Displayed values are from the last successful refresh.</span>
    </p>
    <p v-if="!snapshot && loading" role="status">Loading reference rates…</p>

    <template v-if="snapshot">
      <div class="space-y-1 text-sm text-gray-500 dark:text-gray-400">
        <p v-if="!snapshot.collection_enabled">Rate collection is disabled. Stored observations expire normally.</p>
        <p>Last screen refresh: {{ date(loadedAt) }}. Refreshes every 30 seconds.</p>
        <p>Fresh requires agreement between recent, timestamped sources. Degraded, disputed, stale, and unavailable rates are not eligible references.</p>
      </div>

      <div class="overflow-x-auto rounded border border-gray-200 dark:border-gray-700">
        <table class="w-full text-left text-sm">
          <caption class="sr-only">Current USD reference prices and freshness</caption>
          <thead class="bg-gray-50 dark:bg-gray-800">
            <tr><th>Asset</th><th>USD price</th><th>Status</th><th>Contributing sources</th><th>As of</th><th>Expires</th><th>Eligible reference rate</th></tr>
          </thead>
          <tbody class="divide-y divide-gray-200 dark:divide-gray-700">
            <tr v-for="rate in snapshot.data" :key="rate.coin_id">
              <th scope="row">{{ rate.coin_code.toUpperCase() }}/USD</th>
              <td class="whitespace-nowrap tabular-nums" :title="formatAssetAmount(rate.price).exact">
                {{ formatAssetAmount(rate.price).text }}<span v-if="formatAssetAmount(rate.price).truncated">…</span>
              </td>
              <td :class="referenceState(rate, now).status === 'fresh' ? 'text-green-700 dark:text-green-400' : 'text-amber-700 dark:text-amber-300'">
                {{ referenceState(rate, now).status }}
              </td>
              <td>{{ rate.source_count }}<span v-if="rate.sources.length"> · {{ rate.sources.join(", ") }}</span></td>
              <td>{{ date(rate.as_of) }}</td>
              <td>{{ date(rate.expires_at) }}</td>
              <td>{{ referenceState(rate, now).eligible ? "Yes" : "No" }}</td>
            </tr>
            <tr v-if="!snapshot.data.length"><td colspan="7">No rates are available yet.</td></tr>
          </tbody>
        </table>
      </div>

      <section class="space-y-3" aria-labelledby="providers-heading">
        <h2 id="providers-heading" class="text-lg font-semibold">Providers</h2>
        <div class="overflow-x-auto rounded border border-gray-200 dark:border-gray-700">
          <table class="w-full text-left text-sm">
            <caption class="sr-only">Provider request times and failures</caption>
            <thead class="bg-gray-50 dark:bg-gray-800">
              <tr><th>Provider</th><th>Last attempt</th><th>Last successful response</th><th>Next poll</th><th>Collection status</th></tr>
            </thead>
            <tbody class="divide-y divide-gray-200 dark:divide-gray-700">
              <tr v-for="provider in snapshot.providers" :key="provider.provider">
                <th scope="row">{{ provider.provider }}</th>
                <td>{{ date(provider.last_attempt_at) }}</td>
                <td>{{ date(provider.last_success_at) }}</td>
                <td>{{ date(provider.next_poll_at) }}</td>
                <td>
                  <span v-if="provider.last_error_code" class="text-red-700 dark:text-red-300">{{ provider.last_error_code }} · {{ provider.consecutive_failures }} consecutive failures</span>
                  <span v-else>{{ provider.last_success_at ? "Last request succeeded" : "No successful response yet" }}</span>
                </td>
              </tr>
              <tr v-if="!snapshot.providers.length"><td colspan="5">No provider activity recorded yet.</td></tr>
            </tbody>
          </table>
        </div>
      </section>

      <section class="space-y-2" aria-labelledby="observations-heading">
        <h2 id="observations-heading" class="text-lg font-semibold">Source observations</h2>
        <p class="text-sm text-gray-500 dark:text-gray-400">Receiving a response does not establish when its market price last changed. Observations can include excluded or stale sources.</p>
        <details v-for="rate in snapshot.data" :key="rate.coin_id" class="rounded border border-gray-200 p-3 dark:border-gray-700">
          <summary class="cursor-pointer text-sm font-medium">{{ rate.coin_code.toUpperCase() }} · {{ rate.observations.length }} observations</summary>
          <ul class="mt-3 space-y-3 text-sm">
            <li v-for="observation in rate.observations" :key="observation.provider">
              <p>{{ observation.provider }} · {{ observation.instrument }} · <span :title="formatAssetAmount(observation.price).exact">{{ formatAssetAmount(observation.price).text }}<span v-if="formatAssetAmount(observation.price).truncated">…</span></span> {{ observation.quote_currency }}</p>
              <p class="text-gray-500 dark:text-gray-400">Source time: {{ date(observation.source_updated_at, "Unknown") }} · Received: {{ date(observation.received_at) }}</p>
            </li>
          </ul>
          <p v-if="!rate.observations.length" class="mt-2 text-sm text-gray-500 dark:text-gray-400">No observations yet.</p>
        </details>
      </section>
      <p v-if="usesCoinranking" class="text-sm text-gray-500 dark:text-gray-400">
        Data provided by <a href="https://coinranking.com" target="_blank" rel="noopener noreferrer" class="underline">Coinranking</a>.
      </p>
    </template>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import { useRoute } from "vue-router";
import { formatAssetAmount } from "./exactDecimal";
import { formatConsoleDateTime } from "./consoleDate";
import { referenceState, type RatesResponse } from "./rates";

const route = useRoute();
const testnet = computed(() => route.meta.mode !== "mainnet");
const snapshot = ref<RatesResponse | null>(null);
const loading = ref(false);
const error = ref("");
const loadedAt = ref<string | null>(null);
const now = ref(Date.now());
const usesCoinranking = computed(() => snapshot.value?.providers.some((provider) => provider.provider === "coinranking") ||
  snapshot.value?.data.some((rate) => rate.observations.some((observation) => observation.provider === "coinranking")));
const date = (value: string | null, missing = "—") => formatConsoleDateTime(value) || missing;
let refreshTimer: ReturnType<typeof setInterval>;
let clockTimer: ReturnType<typeof setInterval>;
let request: AbortController | undefined;

async function refresh() {
  if (loading.value) return;
  loading.value = true;
  request = new AbortController();
  try {
    const response = await fetch("/admin/api/rates", {
      cache: "no-store",
      signal: AbortSignal.any([request.signal, AbortSignal.timeout(15000)]),
    });
    if (!response.ok) throw new Error(`Could not refresh rates (${response.status}).`);
    const body: RatesResponse = await response.json();
    if (!Array.isArray(body.data) || !Array.isArray(body.providers) || body.quote_currency !== "USD") {
      throw new Error("The rates response is unavailable.");
    }
    snapshot.value = body;
    loadedAt.value = new Date().toISOString();
    error.value = "";
  } catch (cause) {
    error.value = cause instanceof Error && cause.message.startsWith("Could not refresh rates")
      ? cause.message : "Could not refresh rates. Try again shortly.";
  } finally {
    now.value = Date.now();
    loading.value = false;
  }
}

onMounted(() => {
  void refresh();
  refreshTimer = setInterval(() => void refresh(), 30000);
  clockTimer = setInterval(() => { now.value = Date.now(); }, 1000);
});
onBeforeUnmount(() => {
  clearInterval(refreshTimer);
  clearInterval(clockTimer);
  request?.abort();
});
</script>

<style scoped>
th, td { padding: 0.75rem; vertical-align: top; }
</style>
