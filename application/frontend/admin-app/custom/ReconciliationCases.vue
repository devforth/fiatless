<template>
  <component :is="embedded ? 'section' : 'main'" class="reconciliation-page" :aria-busy="loading">
    <LiveUpdates :topics="['cases']" @change="refresh" />
    <PageHeader v-if="!embedded" title="Reconciliation" subtitle="Payouts whose on-chain outcome is not yet proven.">
      <template #actions><button v-if="mayRead" type="button" :disabled="loading" @click="load">{{ loading ? 'Refreshing…' : 'Refresh' }}</button></template>
    </PageHeader>

    <form v-if="mayFilter" class="case-filters" @submit.prevent="applyFilters">
      <label>Status
        <select v-model="status">
          <option value="">Any status</option><option value="open">Open</option>
          <option value="operator_attention">Needs an operator</option><option value="resolved">Resolved</option>
          <option value="cancelled">Cancelled</option>
        </select>
      </label>
      <label v-if="networks.length">Network
        <select v-model="network"><option value="">All networks</option><option v-for="item in networks" :key="String(item.id)" :value="String(item.id)">{{ item.name }} · {{ item.network }}</option></select>
      </label>
      <button type="submit" :disabled="loading">Find</button>
      <button v-if="status || network" type="button" class="text-button" :disabled="loading" @click="clearFilters">Clear filters</button>
    </form>

    <p v-if="!mayRead" class="state-panel">Ask an administrator for access.</p>
    <p v-else-if="error" role="alert" class="state-panel error">{{ error }}</p>
    <p v-else-if="loading && !readAt" role="status" class="state-panel">Reading cases…</p>
    <p v-else-if="readAt && !rows.length" class="state-panel">{{ appliedFilters ? 'No cases match these filters.' : 'No cases.' }}</p>

    <section v-else-if="readAt" class="case-register">
      <p class="register-count">{{ total ?? rows.length }} cases</p>
      <p v-if="payoutError" class="supplemental-error" role="status">{{ payoutError }}</p>
      <div class="table-scroll">
        <table>
          <caption class="sr-only">Reconciliation cases, newest first</caption>
          <thead><tr><th>Opened</th><th>Payout</th><th>Network</th><th>Status</th><th class="amount">Amount</th><th>Reason</th></tr></thead>
          <tbody>
            <tr v-for="row in rows" :key="String(row.id)">
              <td class="timestamp"><a v-if="can(core.adminUser, 'outbound_reconciliation_cases:show')" :href="recordHref('outbound_reconciliation_cases', String(row.id))">{{ date(row.created_at) }}</a><template v-else>{{ date(row.created_at) }}</template></td>
              <td><a v-if="can(core.adminUser, 'withdrawals:show')" :href="recordHref('withdrawals', foreignKeyOf(row, 'withdrawal_id') || '')" class="mono">{{ short(foreignKeyOf(row, 'withdrawal_id')) }}</a><span v-else class="mono">{{ short(foreignKeyOf(row, 'withdrawal_id')) }}</span></td>
              <td><LedgerChain :record="payoutOf(row) || row" /></td>
              <td><span class="case-status" :class="String(row.status)">{{ statusLabel(row.status) }}</span></td>
              <td class="amount mono"><template v-if="payoutOf(row)"><span :title="amountOf(row).exact">{{ amountOf(row).text }}<span v-if="amountOf(row).truncated">…</span></span><span class="asset-symbol"> {{ payoutOf(row)?._asset_symbol || '' }}</span></template><span v-else class="unavailable">{{ can(core.adminUser, 'withdrawals:list') ? '—' : 'withheld' }}</span></td>
              <td class="reason" :title="row.last_safe_error_code ? `Last probe: ${words(row.last_safe_error_code)}` : undefined">{{ words(row.attention_reason_code || row.reason_code) }}<div v-if="mayFail && offersConsumedNonceExit(row) && foreignKeyOf(row, 'withdrawal_id')" class="case-action"><FailConsumedPayout :withdrawal-id="foreignKeyOf(row, 'withdrawal_id') || ''" :amount="payoutOf(row) ? `${amountOf(row).exact} ${payoutOf(row)?._asset_symbol || ''}`.trim() : undefined" @failed="refresh" @changed="refresh" /></div></td>
            </tr>
          </tbody>
        </table>
      </div>
      <footer v-if="total !== null ? total > LIMIT : rows.length === LIMIT || page > 0" class="case-pagination">
        <span>{{ page * LIMIT + 1 }}–{{ page * LIMIT + rows.length }}<template v-if="total !== null"> of {{ total }}</template></span>
        <div><button type="button" :disabled="loading || page === 0" @click="changePage(-1)">Previous</button><button type="button" :disabled="loading || (total !== null ? (page + 1) * LIMIT >= total : rows.length < LIMIT)" @click="changePage(1)">Next</button></div>
      </footer>
    </section>

    <!-- Read only: no console action moves a sweep leg. -->
    <section v-if="sweepsShown" class="sweep-cases" aria-labelledby="sweep-cases-title">
      <h2 id="sweep-cases-title">Sweep cases</h2>
      <p class="register-count">EVM sweep legs waiting for a person, oldest first.</p>
      <!-- A failed re-read keeps the last rows it had. -->
      <p v-if="sweepError" role="alert" class="supplemental-error">{{ sweepError }}</p>
      <p v-if="sweepCases === null" v-show="!sweepError" role="status" class="state-panel">Reading sweep cases…</p>
      <p v-else-if="!sweepCases.length" class="state-panel">No sweep case needs a person.</p>
      <div v-else class="table-scroll">
        <table>
          <caption class="sr-only">EVM sweep cases waiting for an operator, oldest first</caption>
          <thead><tr><th>Waiting</th><th>Leg</th><th>Network</th><th>Reason</th></tr></thead>
          <tbody>
            <tr v-for="item in sweepCases" :key="item.id">
              <td class="timestamp" :title="date(item.attention_requested_at)">{{ sweepCaseLine(item).waited }}</td>
              <td>{{ sweepCaseLine(item).leg }} <span class="mono unavailable">{{ short(item.leg_id) }}</span></td>
              <td><LedgerChain :record="{ _chain_name: item.chain_name, _chain_network: item.network }" /></td>
              <td class="reason">{{ sweepCaseLine(item).reason }}<span v-if="sweepCaseLine(item).lastCode" class="unavailable"> · {{ sweepCaseLine(item).lastCode }}</span></td>
            </tr>
          </tbody>
        </table>
      </div>
      <p v-if="sweepCases && sweepTotal > sweepCases.length" class="register-count">The oldest {{ sweepCases.length }} of {{ sweepTotal }}.</p>
    </section>
  </component>
</template>

<script setup lang="ts">
// Embedded in Cases, whose top bar names the page: no header, and not the page's main.
defineProps<{ embedded?: boolean }>();
import { computed, onMounted, ref } from 'vue';
import { useCoreStore } from '@/stores/core';
import { callAdminForthApi } from '@/utils';
import { can } from './can';
import { foreignKeyOf } from './addressDisplay';
import { formatConsoleDateTime } from './consoleDate';
import { formatAssetAmount } from './exactDecimal';
import { CONSOLE_BASE_URL } from './consoleUrl';
import { CONSUMED_NONCE_DOOR, offersConsumedNonceExit } from './consumedNonce';
import { loadSweepCases, showsSweepCases, sweepCaseLine, type SweepCase } from './sweeps';
import { runtimeModeMeta } from './deploymentMode';
import FailConsumedPayout from './FailConsumedPayout.vue';
import LedgerChain from './LedgerChain.vue';
import PageHeader from './PageHeader.vue';
import LiveUpdates from './LiveUpdates.vue';

type Row = Record<string, unknown>;
type Filter = { field: string; operator: string; value: unknown };
const LIMIT = 25;
const core = useCoreStore();
const mayRead = computed(() => can(core.adminUser, 'outbound_reconciliation_cases:list'));
const mayFilter = computed(() => can(core.adminUser, 'outbound_reconciliation_cases:filter'));
const mayFail = computed(() => can(core.adminUser, CONSUMED_NONCE_DOOR));
const sweepsShown = computed(() => showsSweepCases(runtimeModeMeta(core.config), mayRead.value));
const sweepCases = ref<SweepCase[] | null>(null);
const sweepTotal = ref(0);
const sweepError = ref('');
const rows = ref<Row[]>([]);
const networks = ref<Row[]>([]);
const payouts = ref<Record<string, Row>>({});
const total = ref<number | null>(null);
const readAt = ref('');
const loading = ref(false);
const error = ref('');
const payoutError = ref('');
const page = ref(0);
const status = ref('');
const network = ref('');
const filters = ref<Filter[]>([]);
const appliedFilters = computed(() => filters.value.length > 0);
const recordHref = (resource: string, id: string) => `${CONSOLE_BASE_URL}/resource/${resource}/show/${encodeURIComponent(id)}`;
const short = (value: unknown) => String(value || '—').slice(0, 8);
const date = (value: unknown) => formatConsoleDateTime(typeof value === 'string' ? value : null) || 'not recorded';
const words = (value: unknown) => typeof value === 'string' ? value.replaceAll('_', ' ') : 'not recorded';
const statusNames: Record<string, string> = { pending: 'Open', running: 'Checking', retry: 'Retrying', operator_attention: 'Needs an operator', resolved: 'Resolved', cancelled: 'Cancelled' };
const statusLabel = (value: unknown) => statusNames[String(value)] || words(value);
const payoutOf = (row: Row) => payouts.value[foreignKeyOf(row, 'withdrawal_id') || ''];
const amountOf = (row: Row) => formatAssetAmount(payoutOf(row)?.amount);
async function read(resourceId: string, requestedFilters: Filter[], limit: number, offset = 0) {
  const result = await callAdminForthApi({ path: '/get_resource_data', method: 'POST', body: { source: 'list', resourceId, limit, offset, filters: requestedFilters, sort: [{ field: resourceId === 'blockchains' ? 'name' : 'created_at', direction: resourceId === 'blockchains' ? 'asc' : 'desc' }] } });
  if (!result || result.error || !Array.isArray(result.data)) throw new Error(result?.error || 'Cases unavailable.');
  return result;
}
// Reads run one at a time, so a signal's answer never lands over a newer page or filter; signals that wait share one read.
let reads = Promise.resolve();
let waiting = false;
async function readSweeps() {
  if (!sweepsShown.value) return;
  try {
    const answer = await loadSweepCases();
    sweepCases.value = answer.cases;
    sweepTotal.value = answer.total;
    sweepError.value = '';
  } catch (cause) { sweepError.value = cause instanceof Error ? cause.message : 'Sweep cases unavailable.'; }
}
// Cases and their payouts land together, so amounts never blink to "—". Sweep cases ride the same read.
async function readPage() {
  const sweeps = readSweeps();
  try { await readPayoutCases(); } finally { await sweeps; }
}
async function readPayoutCases() {
  const result = await read('outbound_reconciliation_cases', filters.value, LIMIT, page.value * LIMIT);
  const ids = [...new Set(result.data.map((row: Row) => foreignKeyOf(row, 'withdrawal_id')).filter(Boolean))];
  let found: Record<string, Row> | null = {};
  if (ids.length && can(core.adminUser, 'withdrawals:list')) {
    try {
      found = Object.fromEntries((await read('withdrawals', [{ field: 'id', operator: 'in', value: ids }], ids.length)).data.map((row: Row) => [String(row.id), row]));
    } catch { found = null; }
  }
  rows.value = result.data;
  total.value = typeof result.total === 'number' ? result.total : null;
  readAt.value = new Date().toISOString();
  // A payout's amount never changes, so the ones already read stay when this read fails.
  if (found) payouts.value = found;
  payoutError.value = found ? '' : 'Payout amounts unavailable.';
}
function load() {
  if (!mayRead.value || loading.value) return;
  loading.value = true;
  reads = reads.then(async () => {
    error.value = '';
    try { await readPage(); } catch (cause) { error.value = cause instanceof Error ? cause.message : 'Cases unavailable.'; }
    finally { loading.value = false; }
  });
}
// A signal re-reads the page in place: filters, page and scroll stay, and a failed read keeps the last good rows.
function refresh() {
  if (!mayRead.value || waiting) return;
  waiting = true;
  reads = reads.then(async () => {
    waiting = false;
    try {
      await readPage();
      error.value = '';
    } catch (cause) { console.error(`reconciliation cases refresh failed: ${cause instanceof Error ? cause.message : String(cause)}`); }
  });
}
function applyFilters() {
  if (loading.value) return;
  filters.value = [];
  if (status.value === 'open') filters.value.push({ field: 'status', operator: 'in', value: ['pending', 'running', 'retry', 'operator_attention'] });
  else if (status.value) filters.value.push({ field: 'status', operator: 'eq', value: status.value });
  if (network.value) filters.value.push({ field: 'blockchain_id', operator: 'eq', value: network.value });
  page.value = 0;
  void load();
}
function clearFilters() { status.value = ''; network.value = ''; applyFilters(); }
function changePage(delta: number) { page.value += delta; void load(); }
onMounted(async () => {
  void load();
  if (mayFilter.value && can(core.adminUser, 'blockchains:list')) {
    try { networks.value = (await read('blockchains', [], 1000)).data; }
    catch { /* The case rows already carry network labels; filtering by status still works. */ }
  }
});
</script>

<style scoped>
.reconciliation-page { color:#E9EEF4; padding:22px 24px 32px; font-size:13px; }
p { margin:0; color:#9AA7B4; line-height:1.55; }
button,select { height:32px; padding:0 12px; border:1px solid #66737F; border-radius:4px; background:#151C23; color:#E9EEF4; font:inherit; }
button { cursor:pointer; white-space:nowrap; }
button:hover { background:#222C36; }
button:disabled { opacity:.5; cursor:default; }
select { min-width:190px; margin-left:8px; }
a { color:#6BA6FF; text-decoration:none; } a:hover { text-decoration:underline; }
.case-filters { display:flex; align-items:center; flex-wrap:wrap; gap:12px; padding:12px 0 18px; }
.case-filters label { color:#9AA7B4; }
.text-button { border:0; background:transparent; color:#6BA6FF; }
.state-panel { border:1px solid #2C3742; border-radius:6px; padding:16px 20px; background:#151C23; }
.register-count { padding:0 0 10px; font-size:12px; }
.table-scroll { overflow-x:auto; border:1px solid #2C3742; border-radius:6px; }
table { width:100%; border-collapse:collapse; text-align:left; }
thead { background:#1C242D; color:#9AA7B4; }
th { height:34px; padding:0 12px; font-size:11px; font-weight:600; letter-spacing:.04em; text-transform:uppercase; white-space:nowrap; }
td { padding:9px 12px; border-top:1px solid #212B35; vertical-align:top; }
tbody tr:hover { background:#151C23; }
.timestamp { white-space:nowrap; color:#9AA7B4; font-size:12px; }
.mono { font-family:ui-monospace,SFMono-Regular,Menlo,monospace; font-variant-numeric:tabular-nums; }
.amount { text-align:right; white-space:nowrap; }.asset-symbol { color:#9AA7B4; font-size:11px; }
.unavailable { color:#85909C; font-family:system-ui,sans-serif; }
.case-status { display:inline-flex; padding:2px 8px; border:1px solid #3E4B58; border-radius:999px; color:#9AA7B4; font-size:11px; white-space:nowrap; }
.case-status.operator_attention { background:#3A2E17; color:#F2B45C; border-color:#5C4620; }
.case-status.resolved { background:#15362A; color:#5DD6A0; border-color:#275443; }
.reason { min-width:200px; line-height:1.4; }
.case-action { margin-top:4px; }
.sweep-cases { margin-top:28px; }
.sweep-cases h2 { margin:0 0 4px; font-size:15px; font-weight:600; color:#E9EEF4; }
.case-pagination { display:flex; align-items:center; justify-content:space-between; gap:12px; padding:14px 0; color:#9AA7B4; font-size:12px; }.case-pagination div { display:flex; align-items:center; gap:12px; }
.error,.supplemental-error { color:#FF8A80; }.supplemental-error { margin:8px 0; }
@media(max-width:800px) { .reconciliation-page { padding:18px 16px; }.case-pagination { flex-wrap:wrap; } }
</style>
