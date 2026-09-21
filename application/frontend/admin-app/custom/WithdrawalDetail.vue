<template>
  <main class="withdrawal-detail text-consoleText" :aria-busy="loading">
    <nav class="mb-5 text-sm text-consoleTextDim" aria-label="Breadcrumb"><a :href="listHref" class="text-consoleLink hover:underline">Withdrawals</a><span class="mx-2" aria-hidden="true">/</span><span aria-current="page">{{ shortAddress(id) }}</span></nav>
    <p v-if="!mayRead" role="alert" class="text-consoleTextDim">Your role cannot read this withdrawal.</p>
    <p v-else-if="loading && !record" role="status" class="text-consoleTextDim">Loading withdrawal…</p>
    <p v-else-if="error" role="alert" class="text-consoleNegative">{{ error }}</p>
    <template v-if="record">
      <header class="mb-6 flex flex-wrap items-start justify-between gap-4">
        <div class="min-w-0 flex-1">
          <div class="flex flex-wrap items-center gap-3">
            <h1 class="min-w-0 text-2xl font-semibold tracking-tight">Withdrawal — <span class="detail-amount font-mono">{{ amount.exact }} {{ symbol }}</span></h1>
            <span class="inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-xs font-semibold" :class="view.pill"><span class="h-[5px] w-[5px] rounded-full" :class="view.dot" aria-hidden="true"></span>{{ record.status === 'confirmed' ? 'Confirmed' : view.label }}</span>
          </div>
          <div class="mt-2 flex flex-wrap items-center gap-2 text-sm text-consoleTextDim"><span class="font-mono" :title="String(record.id)">{{ shortAddress(record.id) }}</span><span aria-hidden="true">·</span><LedgerChain :record="record" /><span>· created {{ date(record.created_at) }}</span></div>
        </div>
        <div class="flex flex-wrap items-center gap-2"><button type="button" class="detail-button" :disabled="loading" @click="load">{{ loading ? 'Refreshing…' : 'Refresh' }}</button><button type="button" class="detail-button" @click="copyRecord">Copy as JSON</button></div>
      </header>
      <p v-if="copyMessage" role="status" class="mb-3 text-xs text-consoleTextDim">{{ copyMessage }}</p>

      <section v-if="record.failure_code || record.last_error" class="failure-panel mb-5 rounded-md border border-pillNegativeEdge bg-pillNegativeFill p-5" aria-labelledby="withdrawal-failure-title">
        <div class="flex flex-wrap items-baseline justify-between gap-2"><h2 id="withdrawal-failure-title" class="text-sm font-semibold text-consoleNegative">{{ record.status === 'failed' ? 'Why it failed' : 'Latest recorded error' }}</h2><span class="text-xs text-consoleTextDim">Last attempt {{ date(record.last_attempt_at) }}</span></div>
        <p v-if="record.failure_code" class="mt-2 text-xs text-consoleTextDim">Failure code <code class="ml-1 text-consoleText">{{ record.failure_code }}</code></p>
        <p class="mt-3 text-sm leading-relaxed">{{ record.failure_message || view.why || 'The payout has an error recorded. Read the response below before taking action.' }}</p>
        <p v-if="view.why && record.failure_message" class="mt-2 text-sm text-consoleTextDim">{{ view.why }}</p>
        <div v-if="record.last_error" class="mt-4 border-t border-pillNegativeEdge pt-3"><h3 class="text-xs font-semibold text-consoleTextDim">Node / worker response</h3><pre class="mt-2 whitespace-pre-wrap break-all font-mono text-xs text-consoleText">{{ record.last_error }}</pre></div>
      </section>

      <div class="detail-grid">
        <section class="detail-panel" aria-labelledby="withdrawal-payout-title">
          <h2 id="withdrawal-payout-title">Payout details</h2>
          <dl>
            <div><dt>Amount</dt><dd><strong class="font-mono font-medium">{{ amount.exact }} {{ symbol }}</strong><span class="detail-note font-mono">Raw {{ record.raw_amount ?? 'not recorded' }}</span></dd></div>
            <div><dt>Asset</dt><dd><LedgerChain :record="record" /><span class="detail-note">{{ symbol }}<span v-if="assetStandard"> · {{ assetStandard }}</span></span></dd></div>
            <div><dt>Destination address</dt><dd v-if="allowedField('destination_address')" class="break-all font-mono">{{ record.destination_address || 'Not recorded' }}</dd><dd v-else class="text-consoleTextFaint">Withheld<span class="detail-note">Your role cannot read this address.</span></dd></div>
            <div><dt>Destination memo</dt><dd v-if="!allowedField('destination_memo')" class="text-consoleTextFaint">Withheld<span class="detail-note">Your role cannot read the destination memo.</span></dd><dd v-else>{{ record.destination_memo || 'Not recorded' }}</dd></div>
            <div><dt>Destination tag</dt><dd v-if="!allowedField('destination_tag')" class="text-consoleTextFaint">Withheld</dd><dd v-else class="font-mono">{{ record.destination_tag ?? 'Not set' }}</dd></div>
            <div><dt>Source</dt><dd>{{ record.source || 'Not recorded' }}<span v-if="record.requested_by" class="detail-note">Requested by {{ record.requested_by }}</span></dd></div>
            <div><dt>Fee policy</dt><dd class="capitalize">{{ record.fee_policy || 'Not recorded' }}</dd></div>
          </dl>
        </section>
        <section class="detail-panel" aria-labelledby="withdrawal-history-title">
          <h2 id="withdrawal-history-title">Processing history</h2>
          <dl>
            <div><dt>Attempts</dt><dd :class="attempts.exhausted ? 'text-consoleNegative' : ''"><span class="font-mono">{{ attempts.text }}</span> {{ attempts.exhausted ? 'spent — no retries remain' : 'used' }}<span v-if="record.next_attempt_at" class="detail-note">Next attempt {{ date(record.next_attempt_at) }}</span></dd></div>
            <div><dt>Transaction hash</dt><dd><a v-if="explorerUrl" :href="explorerUrl" target="_blank" rel="noopener noreferrer" class="break-all font-mono text-consoleLink hover:underline">{{ record.tx_hash }}</a><span v-else-if="record.tx_hash" class="break-all font-mono">{{ record.tx_hash }}</span><span v-else>{{ view.chainProof }}</span></dd></div>
            <div><dt>Broadcast at</dt><dd>{{ record.broadcast_at ? date(record.broadcast_at) : 'No broadcast recorded' }}</dd></div>
            <div><dt>Completed at</dt><dd>{{ record.completed_at ? date(record.completed_at) : 'Not completed' }}<span v-if="record.status === 'failed'" class="detail-note">A terminal failure is not proof of payment.</span></dd></div>
            <div><dt>Status</dt><dd>{{ record.status }}<span class="detail-note">{{ view.chainProof }}</span></dd></div>
            <div><dt>Lease owner</dt><dd class="break-all">{{ record.lease_owner || 'Not held — no worker has this payout claimed' }}</dd></div>
            <div><dt>Lease expires at</dt><dd>{{ record.lease_expires_at ? date(record.lease_expires_at) : 'Not held' }}</dd></div>
            <div><dt>Created / updated</dt><dd>{{ date(record.created_at) }}<span class="detail-note">→ {{ date(record.updated_at) }}</span></dd></div>
          </dl>
        </section>
      </div>

      <section class="detail-panel mt-5" aria-labelledby="withdrawal-attempts-title">
        <h2 id="withdrawal-attempts-title">Attempts<span>Latest evidence recorded on this payout · refreshed {{ date(readAt) }}</span></h2>
        <div class="overflow-x-auto">
          <table class="w-full text-left text-sm"><caption class="sr-only">The latest attempt information recorded on this payout</caption><thead class="bg-consoleRaised text-consoleTextDim"><tr><th scope="col">Recorded attempts</th><th scope="col">Last attempt</th><th scope="col">Outcome</th><th scope="col">Latest answer</th></tr></thead>
            <tbody><tr><td class="font-mono">{{ attempts.text }}</td><td>{{ date(record.last_attempt_at) }}</td><td>{{ record.failure_code || record.status }}</td><td class="max-w-[32rem] break-words">{{ record.last_error || record.failure_message || 'No response recorded' }}</td></tr></tbody>
          </table>
        </div>
        <p class="border-t border-consoleLine px-4 py-3 text-xs text-consoleTextDim">Individual broadcast receipts are not available in this console. This summary does not establish how many broadcasts a node accepted.</p>
      </section>
    </template>
  </main>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { useRoute } from "vue-router";
import { useCoreStore } from "@/stores/core";
import { callAdminForthApi } from "@/utils";
import LedgerChain from "./LedgerChain.vue";
import { can } from "./can";
import { shortAddress, EXPLORER_TX_ANNOTATION } from "./addressDisplay";
import { formatConsoleDateTime } from "./consoleDate";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { formatAssetAmount } from "./exactDecimal";
import { attemptsView, withdrawalView } from "./withdrawalState";
import { runtimeCatalog } from "./catalogData";

type Row = Record<string, unknown>;
const route = useRoute();
const core = useCoreStore();
const id = computed(() => String(route.params.id ?? route.params.primaryKey ?? ""));
const listHref = `${CONSOLE_BASE_URL}/resource/withdrawals`;
const mayRead = computed(() => can(core.adminUser, "withdrawals:show"));
const allowedField = (field: string) => can(core.adminUser, `field:withdrawals.${field}`);
const record = ref<Row | null>(null);
const asset = ref<Row | null>(null);
const loading = ref(false);
const error = ref("");
const readAt = ref("");
const copyMessage = ref("");
const amount = computed(() => formatAssetAmount(record.value?.amount));
const symbol = computed(() => record.value?._asset_symbol || asset.value?.symbol || "asset unavailable");
const assetStandard = computed(() => typeof asset.value?.standard === "string" ? asset.value.standard.replaceAll("_", " ") : "");
const view = computed(() => withdrawalView(record.value ?? {}));
const attempts = computed(() => attemptsView(record.value ?? {}));
const explorerUrl = computed(() => typeof record.value?.[EXPLORER_TX_ANNOTATION] === "string" ? String(record.value[EXPLORER_TX_ANNOTATION]) : "");
const date = (value: unknown) => formatConsoleDateTime(value) || "Not recorded";

async function load() {
  if (!mayRead.value || loading.value) return;
  loading.value = true;
  error.value = "";
  try {
    const result = await callAdminForthApi({ path: "/get_resource_data", method: "POST", body: {
      resourceId: "withdrawals", source: "show", limit: 1, offset: 0,
      filters: [{ field: "id", operator: "eq", value: id.value }], sort: [],
    } });
    if (!result || result.error || !Array.isArray(result.data) || !result.data[0]) throw new Error(result?.error || "This withdrawal could not be found.");
    record.value = result.data[0];
    readAt.value = new Date().toISOString();
    if (can(core.adminUser, "custom:reference.read")) {
      const assets = await runtimeCatalog<Row>(core.adminUser, "assets").catch(() => []);
      asset.value = assets.find((entry) => entry.id === record.value?.chain_asset_id) ?? null;
    }
  } catch (failure) {
    record.value = null;
    error.value = failure instanceof Error ? failure.message : "Could not read this withdrawal.";
  } finally { loading.value = false; }
}

async function copyRecord() {
  try {
    // The resource response has already removed fields the role cannot read.
    await navigator.clipboard.writeText(JSON.stringify(record.value, null, 2));
    copyMessage.value = "Withdrawal JSON copied.";
  } catch { copyMessage.value = "Clipboard unavailable. Copy the visible values directly."; }
}

onMounted(load);
</script>

<style scoped>
.withdrawal-detail { width: 100%; max-width: 1600px; margin: 0 auto; padding: 26px 28px; line-height: 1.55; }
.detail-amount { overflow-wrap: anywhere; font-variant-numeric: tabular-nums; }
.detail-button { @apply border border-consoleLineStrong bg-consoleSurface text-consoleText; min-height: 36px; border-radius: 5px; padding: 7px 12px; font-size: 13px; }
.detail-button:hover:not(:disabled) { @apply bg-consoleRaised; }
.withdrawal-detail a:focus-visible, .detail-button:focus-visible { @apply outline-consoleLink; outline-style: solid; outline-width: 2px; outline-offset: 3px; }
.detail-button:disabled { opacity: .5; cursor: wait; }
.detail-grid { display: grid; grid-template-columns: minmax(0, 1fr) minmax(0, 1fr); gap: 20px; }
.detail-panel { @apply border border-consoleLineStrong bg-consoleSurface; min-width: 0; border-radius: 6px; overflow: hidden; }
.detail-panel > h2 { @apply border-b border-consoleLineStrong; display: flex; flex-wrap: wrap; align-items: baseline; justify-content: space-between; gap: 8px; padding: 16px 20px; font-size: 15px; font-weight: 600; }
.detail-panel > h2 > span { @apply text-consoleTextDim; font-size: 12px; font-weight: 400; }
.detail-panel dl > div { @apply border-b border-consoleLine; display: grid; grid-template-columns: 145px minmax(0, 1fr); gap: 16px; padding: 14px 20px; font-size: 14px; }
.detail-panel dl > div:last-child { border-bottom: 0; }
.detail-panel dt { @apply text-consoleTextDim; font-size: 13px; }
.detail-panel dd { min-width: 0; overflow-wrap: anywhere; }
.detail-note { @apply text-consoleTextDim; display: block; margin-top: 5px; font-size: 12px; }
.detail-panel th, .detail-panel td { padding: 12px 20px; vertical-align: top; }
.detail-panel th { font-weight: 500; font-size: 12px; white-space: nowrap; }
.detail-panel td { @apply border-t border-consoleLine; overflow-wrap: anywhere; }
.detail-panel dd, .detail-panel td, .failure-panel pre { user-select: text; }
@media (max-width: 1000px) { .detail-grid { grid-template-columns: 1fr; } }
@media (max-width: 600px) { .withdrawal-detail { padding: 20px 16px; } .detail-panel dl > div { grid-template-columns: 1fr; gap: 6px; } }
@media(max-width:600px){.withdrawal-detail>header{flex-direction:column;align-items:stretch}.withdrawal-detail>header>div:first-child{width:100%}}
</style>
