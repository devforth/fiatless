<template>
  <main class="payout-detail text-consoleText" :aria-busy="loading">
    <LiveUpdates :topics="['payouts', 'cases']" @change="load" />
    <PageHeader title="Payout">
      <template #actions><a :href="listHref" class="text-consoleLink hover:underline">All payouts</a></template>
    </PageHeader>
    <p v-if="!mayRead" role="alert" class="text-consoleTextDim">Your role cannot read this payout.</p>
    <p v-else-if="loading && !record" role="status" class="text-consoleTextDim">Loading payout…</p>
    <p v-else-if="error" role="alert" class="text-consoleNegative">{{ error }}</p>
    <template v-if="record">
      <div class="flex flex-wrap items-start gap-3">
        <p class="payout-amount font-mono" :title="amount.exact">{{ amount.exact }} <span class="text-base text-consoleTextDim">{{ record._asset_symbol }}</span></p>
        <WithdrawalState :record="record" />
        <InfoTip v-if="view.why" :text="view.why" />
        <FailPayout v-if="mayFail && offersFailPayout(record)" :withdrawal-id="String(record.id)" :amount="`${amount.exact} ${record._asset_symbol || ''}`.trim()" @failed="load" @changed="load" />
      </div>
      <dl class="payout-facts">
        <div><dt>Destination</dt><dd class="break-all font-mono">{{ allowedField('destination_address') ? record.destination_address || '—' : 'Withheld' }}</dd></div>
        <div v-if="usesTag"><dt>Tag</dt><dd class="font-mono">{{ allowedField('destination_tag') ? record.destination_tag ?? '—' : 'Withheld' }}</dd></div>
        <div><dt>Network</dt><dd><LedgerChain :record="record" /></dd></div>
        <div v-if="record.external_id"><dt>Reference</dt><dd class="break-all font-mono">{{ record.external_id }}</dd></div>
        <div><dt>Created</dt><dd>{{ date(record.created_at) }}</dd></div>
        <div v-if="record.completed_at"><dt>Completed</dt><dd>{{ date(record.completed_at) }}</dd></div>
      </dl>
      <ol class="payout-steps" aria-label="Progress">
        <li v-for="step in steps" :key="step.label" :class="stepClass(step.state)" :aria-current="step.state === 'current' ? 'step' : undefined">{{ step.label }}</li>
      </ol>
      <Evidence>
        <dl class="payout-evidence">
          <div>
            <dt>Transaction</dt>
            <dd>
              <a v-if="explorerUrl" :href="explorerUrl" target="_blank" rel="noopener noreferrer" class="break-all font-mono text-consoleLink hover:underline">{{ hash }}</a>
              <span v-else class="break-all font-mono">{{ hash || '—' }}</span>
              <span v-if="view.chainProof" class="block text-consoleTextDim">{{ view.chainProof }}</span>
            </dd>
          </div>
          <div v-if="record._block"><dt>Block</dt><dd class="font-mono">{{ record._block }}</dd></div>
          <div><dt>Fee</dt><dd><span class="font-mono" :title="fee.exact">{{ record._fee == null ? '—' : fee.text }}</span><span v-if="record.fee_policy" class="capitalize text-consoleTextDim"> · {{ record.fee_policy }}</span></dd></div>
          <div><dt>Attempts</dt><dd><WithdrawalAttempts :record="record" /></dd></div>
          <div v-if="record.failure_code || record.last_error">
            <dt>Error</dt>
            <dd>
              <code v-if="record.failure_code">{{ record.failure_code }}</code>
              <span v-if="record.failure_message" class="block">{{ record.failure_message }}</span>
              <pre v-if="record.last_error && record.last_error !== record.failure_message" class="whitespace-pre-wrap break-all font-mono text-xs text-consoleTextDim">{{ record.last_error }}</pre>
            </dd>
          </div>
          <div><dt>Payout ID</dt><dd class="font-mono">{{ record.id }}</dd></div>
          <div v-if="record.chain_transaction_id">
            <dt>On-chain record</dt>
            <dd class="font-mono"><a v-if="mayOpenChainRecord" :href="`${CONSOLE_BASE_URL}/resource/chain_transactions/show/${record.chain_transaction_id}`" class="text-consoleLink hover:underline">{{ record.chain_transaction_id }}</a><span v-else>{{ record.chain_transaction_id }}</span></dd>
          </div>
          <div v-if="record.requested_by"><dt>Requested by</dt><dd class="font-mono">{{ record.requested_by }}</dd></div>
        </dl>
      </Evidence>
    </template>
  </main>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { useRoute } from "vue-router";
import { useCoreStore } from "@/stores/core";
import { callAdminForthApi } from "@/utils";
import Evidence from "./Evidence.vue";
import FailPayout from "./FailPayout.vue";
import InfoTip from "./InfoTip.vue";
import LedgerChain from "./LedgerChain.vue";
import LiveUpdates from "./LiveUpdates.vue";
import PageHeader from "./PageHeader.vue";
import { setPageTitle } from "./pageTitle";
import WithdrawalAttempts from "./WithdrawalAttempts.vue";
import WithdrawalState from "./WithdrawalState.vue";
import { can } from "./can";
import { EXPLORER_TX_ANNOTATION } from "./addressDisplay";
import { TONES } from "./consoleTone";
import { formatConsoleDateTime } from "./consoleDate";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { formatAssetAmount } from "./exactDecimal";
import { displayedHash } from "./explorerLink";
import { FAIL_PAYOUT_DOOR, offersFailPayout } from "./failPayout";
import { usesDestinationTag } from "./withdrawalForm";
import { payoutSteps, withdrawalView, type PayoutStep } from "./withdrawalState";

onMounted(() => setPageTitle("Payout"));

type Row = Record<string, unknown>;
const route = useRoute();
const core = useCoreStore();
const id = computed(() => String(route.params.id ?? route.params.primaryKey ?? ""));
const listHref = `${CONSOLE_BASE_URL}/resource/withdrawals`;
const mayRead = computed(() => can(core.adminUser, "withdrawals:show"));
const mayOpenChainRecord = computed(() => can(core.adminUser, "chain_transactions:show"));
// The route enforces the key, and the backend decides whether the payout qualifies.
const mayFail = computed(() => can(core.adminUser, FAIL_PAYOUT_DOOR));
const allowedField = (field: string) => can(core.adminUser, `field:withdrawals.${field}`);
const record = ref<Row | null>(null);
const loading = ref(false);
const error = ref("");
const amount = computed(() => formatAssetAmount(record.value?.amount));
const fee = computed(() => formatAssetAmount(record.value?._fee));
const view = computed(() => withdrawalView(record.value ?? {}));
const steps = computed(() => payoutSteps(record.value ?? {}));
const usesTag = computed(() => usesDestinationTag(record.value?._chain_code) || record.value?.destination_tag != null);
const explorerUrl = computed(() => typeof record.value?.[EXPLORER_TX_ANNOTATION] === "string" ? String(record.value[EXPLORER_TX_ANNOTATION]) : "");
const hash = computed(() => displayedHash(record.value?.tx_hash, explorerUrl.value));
const date = (value: unknown) => formatConsoleDateTime(value) || "—";
const stepClass = (state: PayoutStep["state"]) => ({
  done: "text-consoleText",
  current: "font-semibold text-consoleText",
  todo: "text-consoleTextFaint",
  stopped: `font-semibold ${TONES[view.value.tone].text}`,
})[state];

let again = false;
async function load() {
  if (!mayRead.value) return;
  // A change during a read may have missed it: read once more after.
  if (loading.value) { again = true; return; }
  loading.value = true;
  try {
    const result = await callAdminForthApi({ path: "/get_resource_data", method: "POST", body: {
      resourceId: "withdrawals", source: "show", limit: 1, offset: 0,
      filters: [{ field: "id", operator: "eq", value: id.value }], sort: [],
    } });
    if (!result || result.error || !Array.isArray(result.data) || !result.data[0]) throw new Error(result?.error || "This payout could not be found.");
    record.value = result.data[0];
    error.value = "";
  } catch (failure) {
    // A failed re-read keeps the last one on screen.
    if (!record.value) error.value = failure instanceof Error ? failure.message : "Could not read this payout.";
  } finally { loading.value = false; }
  if (again) { again = false; await load(); }
}

onMounted(load);
</script>

<style scoped>
.payout-detail { width: 100%; max-width: 1100px; margin: 0 auto; padding: 26px 28px; line-height: 1.55; }
.payout-amount { font-size: 26px; font-weight: 600; overflow-wrap: anywhere; font-variant-numeric: tabular-nums; }
.payout-facts { display: grid; grid-template-columns: repeat(auto-fit, minmax(180px, 1fr)); gap: 12px 24px; margin: 20px 0; }
.payout-facts dt, .payout-evidence dt { @apply text-consoleTextDim; font-size: 12px; }
.payout-facts dd { min-width: 0; font-size: 14px; overflow-wrap: anywhere; user-select: text; }
.payout-steps { display: flex; flex-wrap: wrap; gap: 8px; margin: 0 0 20px; padding: 0; list-style: none; font-size: 13px; }
.payout-steps li + li::before { @apply text-consoleTextFaint; content: "→"; margin-right: 8px; font-weight: 400; }
.payout-evidence > div { display: grid; grid-template-columns: 130px minmax(0, 1fr); gap: 12px; padding: 6px 0; }
.payout-evidence dd { min-width: 0; overflow-wrap: anywhere; user-select: text; }
.payout-detail a:focus-visible { @apply outline-consoleLink; outline-style: solid; outline-width: 2px; outline-offset: 3px; }
@media (max-width: 600px) { .payout-detail { padding: 20px 16px; } .payout-evidence > div { grid-template-columns: 1fr; gap: 2px; } }
</style>
