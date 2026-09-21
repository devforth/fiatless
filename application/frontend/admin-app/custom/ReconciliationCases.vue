<template>
  <main class="reconciliation-page" :aria-busy="loading">
    <header class="page-heading">
      <div>
        <h1>Reconciliation cases</h1>
        <p>Payouts whose broadcast outcome still needs chain evidence. One row per unmatched transfer.</p>
      </div>
      <button v-if="mayRead" type="button" :disabled="loading" @click="load">{{ loading ? 'Refreshing…' : 'Refresh cases' }}</button>
    </header>

    <form v-if="mayFilter" class="case-filters" @submit.prevent="applyFilters">
      <label>Status
        <select v-model="status">
          <option value="">Any status</option><option value="open">Open</option>
          <option value="operator_attention">Needs an operator</option><option value="resolved">Resolved</option>
          <option value="cancelled">Cancelled</option>
        </select>
      </label>
      <label v-if="networks.length">Chain
        <select v-model="network"><option value="">All chains</option><option v-for="item in networks" :key="String(item.id)" :value="String(item.id)">{{ item.name }} · {{ item.network }}</option></select>
      </label>
      <button type="submit" :disabled="loading">Find</button>
      <button v-if="status || network" type="button" class="text-button" :disabled="loading" @click="clearFilters">Clear filters</button>
      <span class="sort-note">Default order: newest case first</span>
    </form>

    <p v-if="!mayRead" class="state-panel">Your role does not grant access to reconciliation cases.</p>
    <p v-else-if="error" role="alert" class="state-panel error">{{ error }} No queue health is inferred from an unread source.</p>
    <p v-else-if="loading && !readAt" role="status" class="state-panel">Reading reconciliation cases…</p>

    <template v-else-if="readAt">
      <section v-if="!rows.length" class="empty-state">
        <div class="empty-marker" aria-hidden="true">—</div>
        <div>
          <h2>{{ appliedFilters ? 'No cases match these filters.' : 'No reconciliation cases are recorded.' }}</h2>
          <p>This queue holds payouts whose broadcast result needs to be reconciled with the chain. A case preserves the evidence while the lane checks what happened.</p>
          <p class="read-evidence">Cases read {{ date(readAt) }} (your local time). This is the case register; it does not establish when every outbound lane last checked its chain.</p>
          <p>{{ appliedFilters ? 'A filter is applied. Clear it to read the whole case register.' : 'No filter is applied — this is the whole case register, not a filtered view of it.' }}</p>
          <div class="empty-links">
            <a v-if="can(core.adminUser, 'withdrawals:list')" :href="resourceHref('withdrawals')">Open Withdrawals <span aria-hidden="true">→</span></a>
            <a v-if="can(core.adminUser, 'chain_sync_checkpoints:list')" :href="resourceHref('chain_sync_checkpoints')">Open Chain Sync <span aria-hidden="true">→</span></a>
          </div>
        </div>
      </section>

      <div class="case-explanation">
        <section>
          <h2>What opens a case</h2>
          <p>The outbound lane records the uncertainty instead of assuming a payout failed.</p>
          <ul>
            <li>A broadcast was sent, but its outcome could not be established.</li>
            <li>The node could not provide enough evidence to settle the transfer.</li>
            <li>Retries exhausted their budget and the lane asked for an operator.</li>
          </ul>
        </section>
        <section>
          <h2>What happens once one is open</h2>
          <p>A case keeps the outcome and the reason on the record.</p>
          <ul>
            <li><strong>The lane reconciles the existing transfer.</strong> It checks the persisted transaction before deciding what can happen next.</li>
            <li><strong>Unresolved evidence stays visible.</strong> The case retains its reason and the most recent safe error.</li>
            <li><strong>Resolution is explicit.</strong> The record names the resolution code, actor and time.</li>
          </ul>
        </section>
      </div>

      <section class="case-register">
        <div class="register-heading">
          <h2>{{ rows.length ? 'Case register' : 'What a case looks like when one opens' }}</h2>
          <p>{{ rows.length ? `${total ?? rows.length} cases${appliedFilters ? ' matching this filter' : ''} · newest first` : 'Seven columns — the remaining evidence lives on the case page.' }}</p>
        </div>
        <p v-if="payoutError" class="supplemental-error" role="status">{{ payoutError }}</p>
        <div class="table-scroll">
          <table>
            <caption class="sr-only">Reconciliation cases, newest first</caption>
            <thead><tr><th>Opened</th><th>Case</th><th>Payout</th><th>Chain</th><th>Status</th><th class="amount">Amount</th><th>Why it opened</th></tr></thead>
            <tbody>
              <tr v-for="row in rows" :key="String(row.id)">
                <td class="timestamp">{{ date(row.created_at) }}</td>
                <td><a v-if="can(core.adminUser, 'outbound_reconciliation_cases:show')" :href="recordHref('outbound_reconciliation_cases', String(row.id))" class="mono">{{ short(row.id) }}</a><span v-else class="mono">{{ short(row.id) }}</span></td>
                <td><a v-if="can(core.adminUser, 'withdrawals:show')" :href="recordHref('withdrawals', foreignKeyOf(row, 'withdrawal_id') || '')" class="mono">{{ short(foreignKeyOf(row, 'withdrawal_id')) }}</a><span v-else class="mono">{{ short(foreignKeyOf(row, 'withdrawal_id')) }}</span></td>
                <td><LedgerChain :record="payoutOf(row) || row" /></td>
                <td><span class="case-status" :class="String(row.status)">{{ statusLabel(row.status) }}</span></td>
                <td class="amount mono"><template v-if="payoutOf(row)"><span :title="amountOf(row).exact">{{ amountOf(row).text }}<span v-if="amountOf(row).truncated">…</span></span><span class="asset-symbol"> {{ payoutOf(row)?._asset_symbol || '' }}</span></template><span v-else class="unavailable">{{ can(core.adminUser, 'withdrawals:list') ? 'no answer' : 'withheld' }}</span></td>
                <td class="reason"><strong>{{ words(row.attention_reason_code || row.reason_code) }}</strong><span v-if="row.last_safe_error_code">Last probe: {{ words(row.last_safe_error_code) }}</span><span v-if="row.resolution_code">Resolved: {{ words(row.resolution_code) }}</span></td>
              </tr>
              <tr v-if="!rows.length"><td colspan="7" class="no-rows">{{ appliedFilters ? 'No rows match this view.' : 'Rows appear here when the reconciliation lane opens a case. There are no rows to show.' }}</td></tr>
            </tbody>
          </table>
        </div>
        <footer v-if="rows.length || page > 0" class="case-pagination">
          <span>Showing {{ page * LIMIT + 1 }}–{{ page * LIMIT + rows.length }}<template v-if="total !== null"> of {{ total }}</template> cases</span>
          <div><button type="button" :disabled="loading || page === 0" @click="changePage(-1)">Previous</button><span>Page {{ page + 1 }}</span><button type="button" :disabled="loading || (total !== null ? (page + 1) * LIMIT >= total : rows.length < LIMIT)" @click="changePage(1)">Next</button></div>
        </footer>
      </section>
    </template>
  </main>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue';
import { useCoreStore } from '@/stores/core';
import { callAdminForthApi } from '@/utils';
import { can } from './can';
import { foreignKeyOf } from './addressDisplay';
import { formatConsoleDateTime } from './consoleDate';
import { formatAssetAmount } from './exactDecimal';
import { CONSOLE_BASE_URL } from './consoleUrl';
import LedgerChain from './LedgerChain.vue';

type Row = Record<string, unknown>;
type Filter = { field: string; operator: string; value: unknown };
const LIMIT = 25;
const core = useCoreStore();
const mayRead = computed(() => can(core.adminUser, 'outbound_reconciliation_cases:list'));
const mayFilter = computed(() => can(core.adminUser, 'outbound_reconciliation_cases:filter'));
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
const resourceHref = (resource: string) => `${CONSOLE_BASE_URL}/resource/${resource}`;
const recordHref = (resource: string, id: string) => `${resourceHref(resource)}/show/${encodeURIComponent(id)}`;
const short = (value: unknown) => String(value || '—').slice(0, 8);
const date = (value: unknown) => formatConsoleDateTime(typeof value === 'string' ? value : null) || 'not recorded';
const words = (value: unknown) => typeof value === 'string' ? value.replaceAll('_', ' ') : 'not recorded';
const statusNames: Record<string, string> = { pending: 'Open', running: 'Checking', retry: 'Retrying', operator_attention: 'Needs an operator', resolved: 'Resolved', cancelled: 'Cancelled' };
const statusLabel = (value: unknown) => statusNames[String(value)] || words(value);
const payoutOf = (row: Row) => payouts.value[foreignKeyOf(row, 'withdrawal_id') || ''];
const amountOf = (row: Row) => formatAssetAmount(payoutOf(row)?.amount);
async function read(resourceId: string, requestedFilters: Filter[], limit: number, offset = 0) {
  const result = await callAdminForthApi({ path: '/get_resource_data', method: 'POST', body: { source: 'list', resourceId, limit, offset, filters: requestedFilters, sort: [{ field: resourceId === 'blockchains' ? 'name' : 'created_at', direction: resourceId === 'blockchains' ? 'asc' : 'desc' }] } });
  if (!result || result.error || !Array.isArray(result.data)) throw new Error(result?.error || 'The case register could not be read.');
  return result;
}
async function load() {
  if (!mayRead.value || loading.value) return;
  loading.value = true;
  error.value = '';
  payoutError.value = '';
  try {
    const result = await read('outbound_reconciliation_cases', filters.value, LIMIT, page.value * LIMIT);
    rows.value = result.data;
    total.value = typeof result.total === 'number' ? result.total : null;
    readAt.value = new Date().toISOString();
    payouts.value = {};
    const ids = [...new Set(rows.value.map((row) => foreignKeyOf(row, 'withdrawal_id')).filter(Boolean))];
    if (ids.length && can(core.adminUser, 'withdrawals:list')) {
      try {
        const result = await read('withdrawals', [{ field: 'id', operator: 'in', value: ids }], ids.length);
        payouts.value = Object.fromEntries(result.data.map((row: Row) => [String(row.id), row]));
      } catch {
        payoutError.value = 'Payout amounts could not be read. Case evidence remains available.';
      }
    }
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : 'The case register could not be read.';
  } finally { loading.value = false; }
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
.page-heading { display:flex; justify-content:space-between; align-items:flex-start; flex-wrap:wrap; gap:16px; margin-bottom:20px; }
h1 { font-size:20px; font-weight:600; letter-spacing:-.01em; margin:0 0 4px; }
h2 { font-size:15px; font-weight:600; margin:0 0 8px; }
p { margin:0; color:#9AA7B4; line-height:1.55; }
button,select { height:32px; padding:0 12px; border:1px solid #66737F; border-radius:4px; background:#151C23; color:#E9EEF4; font:inherit; }
button { cursor:pointer; white-space:nowrap; }
button:hover { background:#222C36; }
button:disabled { opacity:.5; cursor:default; }
select { min-width:190px; margin-left:8px; }
a { color:#6BA6FF; text-decoration:none; } a:hover { text-decoration:underline; }
.case-filters { display:flex; align-items:center; flex-wrap:wrap; gap:12px; padding:12px 0 18px; }
.case-filters label { color:#9AA7B4; }
.sort-note { color:#85909C; margin-left:auto; font-size:12px; }
.text-button { border:0; background:transparent; color:#6BA6FF; }
.state-panel,.empty-state { border:1px solid #2C3742; border-radius:6px; padding:24px; background:#151C23; }
.empty-state { display:flex; gap:18px; margin:4px 0 24px; }
.empty-state p { max-width:100ch; margin-top:10px; }
.empty-marker { width:32px; height:32px; border:1px solid #3E4B58; border-radius:50%; color:#9AA7B4; display:flex; align-items:center; justify-content:center; flex-shrink:0; }
.read-evidence { font-size:12px; color:#85909C; }
.empty-links { display:flex; gap:24px; margin-top:20px; }
.case-explanation { display:grid; grid-template-columns:1fr 1fr; gap:32px; margin:24px 0; }
.case-explanation section { border-top:1px solid #2C3742; padding-top:16px; }
ul { padding:0; margin:12px 0 0; list-style:none; }
li { padding:10px 0; border-top:1px solid #212B35; color:#9AA7B4; line-height:1.5; }
li strong { display:block; font-weight:500; color:#E9EEF4; }
.register-heading { padding:14px 0; }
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
.reason { min-width:200px; line-height:1.4; }.reason strong { display:block; font-weight:500; }.reason span { display:block; font-size:12px; color:#85909C; margin-top:3px; }
.no-rows { color:#85909C; padding:22px 12px; }
.case-pagination { display:flex; align-items:center; justify-content:space-between; gap:12px; padding:14px 0; color:#9AA7B4; font-size:12px; }.case-pagination div { display:flex; align-items:center; gap:12px; }
.error,.supplemental-error { color:#FF8A80; }.supplemental-error { margin:8px 0; }
@media(max-width:800px) { .case-explanation { grid-template-columns:1fr; gap:16px; }.reconciliation-page { padding:18px 16px; }.sort-note { margin-left:0; }.case-pagination { flex-wrap:wrap; }.empty-state { padding:18px; }.empty-marker { display:none; } }
</style>
