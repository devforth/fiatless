<template>
  <main class="p-6 text-consoleText" :aria-busy="loading">
    <LiveUpdates :topics="['transactions']" @change="load" />
    <PageHeader :title="title" />
    <p v-if="!mayRead" class="text-sm text-consoleTextDim">Ask an administrator for access.</p>
    <p v-else-if="error" role="alert" class="text-sm text-consoleNegative">{{ error }}</p>
    <p v-else-if="!record" role="status" class="text-sm text-consoleTextDim">Loading…</p>
    <template v-else>
      <div class="flex flex-wrap items-center gap-3">
        <span class="console-figure text-2xl font-semibold" :class="credit ? 'text-consolePositive' : ''" :title="amount.exact">{{ credit ? "+" : "" }}{{ amount.text }}<span v-if="amount.truncated" aria-hidden="true">…</span></span>
        <span class="text-base text-consoleTextDim">{{ record.symbol }}</span>
        <span class="inline-flex items-center gap-1.5 whitespace-nowrap rounded-full border px-2.5 py-0.5 text-xs font-semibold" :class="state.pill" :title="state.title">
          <span class="h-1.5 w-1.5 shrink-0 rounded-full" :class="state.dot" aria-hidden="true" />{{ state.label }}<span v-if="state.detail" class="font-normal tabular-nums opacity-80">({{ state.detail }})</span>
        </span>
      </div>

      <dl class="facts mt-5">
        <div v-if="payment"><dt>Customer</dt><dd>{{ record.customer }}</dd></div>
        <div v-else><dt>Wallet</dt><dd><component :is="walletHref ? 'a' : 'span'" :href="walletHref" class="font-mono" :class="walletHref ? 'text-consoleLink hover:underline' : ''" :title="String(record.wallet_id ?? '')">{{ shortAddress(record.wallet_id) }}</component></dd></div>
        <div><dt>Network</dt><dd><LedgerChain :record="record" /></dd></div>
        <div><dt>Time</dt><dd>{{ date(record.event_time) }}</dd></div>
        <div><dt>From</dt><dd class="break-all font-mono">{{ party("sender_address") }}</dd></div>
        <div><dt>To</dt><dd class="break-all font-mono">{{ party(payment ? "deposit_address" : "recipient_address") }}</dd></div>
      </dl>

      <Evidence class="mt-5" @toggle="evidenceOpen = true">
        <dl class="facts">
          <div><dt>Transaction</dt><dd class="break-all font-mono"><a v-if="explorer" :href="explorer" target="_blank" rel="noopener noreferrer" class="text-consoleLink hover:underline">{{ hash }} ↗</a><template v-else>{{ hash || "—" }}</template></dd></div>
          <div><dt>Block</dt><dd class="console-figure">{{ record.block_position ?? "—" }}</dd></div>
          <div><dt>Confirmations</dt><dd>{{ confirmations }}</dd></div>
          <div><dt>Confirmed</dt><dd>{{ date(record.confirmed_at) }}</dd></div>
          <div v-if="!payment"><dt>Fee</dt><dd class="console-figure">{{ record.fee ?? "—" }}</dd></div>
        </dl>
        <a v-if="chainHref" :href="chainHref" class="mt-3 inline-block text-consoleLink hover:underline">Open on-chain record</a>
        <!-- Mounted on first open: it asks the node for inputs and outputs, and hides itself off Bitcoin. -->
        <BitcoinTransactionFlow v-if="evidenceOpen && mayRead" class="mt-4" :record="record" :resource="flowResource" />
      </Evidence>
    </template>
  </main>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { useRoute } from "vue-router";
import { useCoreStore } from "@/stores/core";
import { callAdminForthApi } from "@/utils";
import PageHeader from "./PageHeader.vue";
import { setPageTitle } from "./pageTitle";
import Evidence from "./Evidence.vue";
import LedgerChain from "./LedgerChain.vue";
import BitcoinTransactionFlow from "./BitcoinTransactionFlow.vue";
import LiveUpdates from "./LiveUpdates.vue";
import { can } from "./can";
import { EXPLORER_TX_ANNOTATION, foreignKeyOf, shortAddress } from "./addressDisplay";
import { formatConsoleDateTime } from "./consoleDate";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { formatAssetAmount, isPositiveExactDecimal } from "./exactDecimal";
import { displayedHash } from "./explorerLink";
import { formatConfirmationProgress } from "./confirmationProgress";
import { transactionStateSummary } from "./transactionState";

// One layout for /resource/payments/show/:id and /resource/wallet_transactions/show/:id; the payment id is the movement's id.
const route = useRoute();
const core = useCoreStore();
const resourceId = String(route.meta.resourceId ?? "wallet_transactions");
const payment = resourceId === "payments";
// One object for the page's life: BitcoinTransactionFlow re-asks the node whenever its props change identity.
const flowResource = { resourceId };
const title = payment ? "Payment" : "Movement";
onMounted(() => setPageTitle(title));
const mayRead = computed(() => can(core.adminUser, `${resourceId}:show`));

const record = ref<Record<string, any> | null>(null);
const loading = ref(false);
const error = ref("");
const evidenceOpen = ref(false);

const value = computed(() => (payment ? record.value?.amount : record.value?.wallet_amount));
const amount = computed(() => formatAssetAmount(value.value));
const credit = computed(() => isPositiveExactDecimal(value.value));
const state = computed(() => transactionStateSummary(record.value ?? {}));
const explorer = computed(() => (typeof record.value?.[EXPLORER_TX_ANNOTATION] === "string" ? record.value[EXPLORER_TX_ANNOTATION] : ""));
const hash = computed(() => displayedHash(record.value?.tx_hash, explorer.value));
const confirmations = computed(() => {
  const row = record.value ?? {};
  if (row.confirmation_mode !== "count") return formatConfirmationProgress(row).headline;
  // Settled: the count keeps growing forever, and "178148 of 1" reads like an error.
  if (row.state === "confirmed") return `${row.required_confirmation_count ?? "—"} required · met`;
  return `${row.current_confirmation_count ?? "—"} of ${row.required_confirmation_count ?? "—"}`;
});
const walletHref = computed(() => (record.value?.wallet_id && can(core.adminUser, "wallets:show") ? `${CONSOLE_BASE_URL}/resource/wallets/show/${encodeURIComponent(record.value.wallet_id)}` : undefined));
const chainHref = computed(() => {
  const id = foreignKeyOf(record.value, "chain_transaction_id");
  return id && can(core.adminUser, "chain_transactions:show") ? `${CONSOLE_BASE_URL}/resource/chain_transactions/show/${encodeURIComponent(id)}` : "";
});
const date = (at: unknown) => formatConsoleDateTime(at) || "—";
// A withheld column is absent from the response, so the key decides between "Withheld" and "Not recorded".
const party = (column: string) => can(core.adminUser, `field:${resourceId}.${column}`) ? record.value?.[column] || "Not recorded" : "Withheld";

let again = false;
async function load() {
  if (!mayRead.value) return;
  // A change during a read may have missed it: read once more after.
  if (loading.value) { again = true; return; }
  loading.value = true;
  try {
    const result = await callAdminForthApi({ path: "/get_resource_data", method: "POST", body: {
      resourceId, source: "show", limit: 1, offset: 0,
      filters: [{ field: "id", operator: "eq", value: String(route.params.id ?? "") }], sort: [],
    } });
    if (!result || result.error || !Array.isArray(result.data) || !result.data[0]) throw new Error(result?.error || `This ${title.toLowerCase()} could not be found.`);
    // Updated in place, same object: see flowResource.
    if (record.value) Object.assign(record.value, result.data[0]);
    else record.value = result.data[0];
    error.value = "";
  } catch (failure) {
    // A failed re-read keeps the last one on screen.
    if (!record.value) error.value = failure instanceof Error ? failure.message : `Could not read this ${title.toLowerCase()}.`;
  } finally {
    loading.value = false;
  }
  if (again) { again = false; await load(); }
}

onMounted(load);
</script>

<style scoped>
.facts { @apply grid gap-x-8 gap-y-3 text-sm; grid-template-columns: repeat(auto-fill, minmax(16rem, 1fr)); }
.facts dt { @apply text-xs text-consoleTextDim; }
.facts dd { @apply mt-0.5; }
</style>
