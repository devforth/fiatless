<template>
  <div class="p-6 text-consoleText" :aria-busy="loading">
    <section v-if="noPermissions" class="max-w-xl rounded-md border border-consoleLineStrong bg-consoleSurface p-6">
      <h1 class="text-xl font-semibold">Your role holds no permissions</h1>
      <p class="mt-3 text-sm text-consoleTextDim">You are signed in as <span class="console-figure text-consoleText">{{ roleName }}</span>, but that role grants nothing on this deployment.</p>
      <p class="mt-3 text-sm text-consoleTextDim">Ask an administrator to grant your role <code class="text-consoleText">wallets:show</code> to see balances, or <code class="text-consoleText">withdrawals:list</code> to see the payout queue.</p>
      <button type="button" class="mt-5 rounded border border-consoleLineLoud px-3 py-2 text-sm hover:bg-consoleRaised" @click="signOut">Sign out</button>
    </section>
    <template v-else>
      <div class="flex flex-wrap items-start justify-between gap-4">
        <div class="min-w-0">
          <h1 class="text-[20px] font-semibold tracking-[-0.01em]">Payout readiness</h1>
          <p class="mt-1 text-sm leading-5">
            <template v-if="masthead.asOf">Chain data as of <span class="console-figure font-medium">{{ masthead.asOf }}</span><span class="text-consoleTextDim"> ({{ masthead.age }}) · oldest: {{ masthead.oldest }}</span><span v-if="masthead.unattributed" class="font-medium text-consoleWarning"> · {{ masthead.unattributed }}</span></template>
            <template v-else>Chain data not read yet.</template>
          </p>
        </div>
        <div class="flex flex-wrap items-center gap-3">
          <span role="status" class="text-xs text-consoleTextDim">Screen read at <span class="console-figure">{{ screenReadAt }}</span> · every 30 s</span>
          <button v-if="mayRead" type="button" class="h-8 rounded border border-consoleLineLoud bg-consoleRaised px-3 text-[13px] hover:bg-consoleSurface disabled:opacity-50" :disabled="loading" @click="refresh">{{ loading ? "Refreshing…" : "Refresh" }}</button>
        </div>
      </div>
      <p v-if="loadError" class="mt-4 text-sm text-consoleNegative" role="alert">{{ loadError }}</p>
      <p v-if="!mayRead" class="mt-4 text-sm text-consoleTextDim">Your role does not grant <code>wallets:show</code>. Ask an administrator for access to these balances.</p>
      <p v-else-if="!cards.length && !loadError" class="mt-4 text-sm text-consoleTextDim" role="status">{{ loading ? 'Reading treasury balances…' : 'No chain has a treasury on this deployment yet.' }}</p>
      <template v-if="mayRead && cards.length">
        <div class="mb-1 mt-4 flex flex-wrap items-baseline gap-x-3"><h2 class="text-[15px] font-semibold">Payable now</h2><p class="text-xs text-consoleTextDim">Confirmed effects at each treasury, as of that chain's last successful scan. Linked figures open its explorer.</p></div>
        <p class="mb-3 text-xs leading-[1.5] text-consoleTextFaint">Excludes unswept deposits, amounts below the confirmation policy and reverted transactions. Unattributed coins are unowned in the ledger; no console or CLI action repairs a missing sweep link.</p>
        <div class="grid grid-cols-1 items-start gap-3 xl:grid-cols-2">
          <section v-for="card in cards" :key="card.blockchainId" class="min-w-0 overflow-hidden rounded-md border bg-consoleSurface"
            :class="[card.compact ? '' : 'xl:col-span-2', card.tone === 'negative' ? 'border-consoleLineStrong border-l-[3px] border-l-consoleNegative' : card.composed ? 'border-consoleLineStrong' : 'border-dashed border-consoleLineLoud']"
            :role="card.tone === 'negative' ? 'alert' : undefined" :aria-label="`${card.chainName} treasury`">
            <header class="flex flex-wrap items-center gap-2 border-b border-consoleLine px-4 py-2">
              <span class="h-[9px] w-[9px] shrink-0 rounded-full bg-current" :class="chainHue(card.chainCode)" aria-hidden="true"></span>
              <h3 class="text-[15px] font-semibold">{{ card.chainName }}</h3>
              <span class="rounded-full border border-consoleLineStrong bg-consoleRaised px-2 text-xs leading-5 text-consoleTextDim">{{ card.network }}</span>
              <span v-if="card.badge" class="rounded-full border px-2 text-xs font-semibold leading-5" :class="TONES[card.tone].pill">{{ card.badge }}</span>
              <span v-if="card.scannedAt" class="ml-auto text-xs text-consoleTextDim">as of <span class="console-figure">{{ card.scanned }}</span> · {{ card.lag ? `${card.lag} behind head` : 'at head' }}</span>
            </header>
            <p v-if="!card.composed" class="px-4 py-3 text-[13px] leading-5 text-consoleTextDim">No canonical scanner checkpoint is available for this chain. No observed balance can be presented as current.</p>
            <p v-else-if="card.sharedReason" class="px-4 py-3 text-[13px] leading-5">{{ card.sharedReason }}</p>
            <p v-else-if="!card.assets.length" class="px-4 py-3 text-[13px] text-consoleTextDim">Nothing seen yet at this treasury.</p>
            <div v-else class="overflow-x-auto">
              <table class="w-full text-[13px]">
                <thead><tr class="border-b border-consoleLine text-xs uppercase tracking-[0.04em] text-consoleTextDim"><th scope="col" class="px-4 py-1.5 text-left font-semibold">Asset</th><th scope="col" class="px-4 py-1.5 text-right font-semibold">Payable now</th><th scope="col" class="px-4 py-1.5 text-right font-semibold">Ledger</th></tr></thead>
                <tbody><template v-for="asset in card.assets" :key="asset.key">
                  <tr class="border-t border-consoleLine align-top">
                    <td class="px-4 pb-1 pt-2"><div class="font-medium">{{ asset.symbol }}</div><div class="text-xs text-consoleTextFaint">{{ asset.name }}<template v-if="asset.standard"> · {{ asset.standard }}</template></div></td>
                    <td class="px-4 pb-1 pt-2 text-right">
                      <span v-if="asset.view.withheld" class="text-lg font-semibold text-consoleTextFaint">withheld</span>
                      <component :is="card.explorer ? 'a' : 'span'" v-else :href="card.explorer ?? undefined" :target="card.explorer ? '_blank' : undefined" :rel="card.explorer ? 'noopener noreferrer' : undefined" class="console-figure inline-flex items-baseline gap-1 whitespace-nowrap" :class="[asset.view.demoted ? 'text-[18px] font-normal text-consoleTextDim' : 'text-[20px] font-semibold', card.explorer ? 'border-b border-consoleLineLoud hover:text-consoleLink' : '']" :aria-label="`${asset.formatted.exact} ${asset.symbol}${card.explorer ? ', view treasury on explorer' : ''}`">
                        {{ asset.formatted.text }}<span v-if="asset.formatted.truncated" class="text-consoleWarning" aria-hidden="true">…</span><span class="font-sans text-xs font-normal text-consoleTextDim">{{ asset.symbol }}</span><span v-if="card.explorer" class="ml-1 text-sm text-consoleLink" aria-hidden="true">↗</span>
                      </component>
                      <p v-if="asset.formatted.truncated && !asset.view.withheld" class="text-xs text-consoleTextFaint">truncated at 8 decimals · exact <span class="console-figure">{{ asset.formatted.exact }}</span></p>
                      <p v-if="!asset.view.withheld" class="mt-0.5 text-xs text-consoleTextFaint">{{ asset.usd }}</p>
                    </td>
                    <td class="px-4 pb-1 pt-2 text-right"><template v-if="asset.ledger"><div class="console-figure text-sm text-consoleTextDim" :title="asset.ledger.exact">{{ asset.ledger.text }}<span v-if="asset.ledger.truncated" class="text-consoleWarning">…</span></div><p class="text-xs text-consoleTextFaint">confirmed<template v-if="asset.held !== null"> · {{ asset.held }} held</template><template v-if="asset.available !== null"> · {{ asset.available }} available</template></p></template><span v-else class="text-xs text-consoleTextFaint">not compared</span></td>
                  </tr>
                  <tr v-if="asset.shortfall"><td colspan="3" class="px-4 pb-3 pt-1"><p class="border-l-2 border-consoleWarning pl-2.5 text-xs leading-[1.5] text-consoleTextDim"><span class="font-semibold text-consoleWarning">Unattributed at treasury: <span class="console-figure" :title="asset.shortfall.exact">{{ asset.shortfall.text }}<span v-if="asset.shortfall.truncated">…</span> {{ asset.symbol }}</span></span><template v-if="asset.unattributedPercent"> ({{ asset.unattributedPercent }} of this balance)</template><template v-if="asset.ledger"> — the ledger confirms {{ asset.ledger.text }}<span v-if="asset.ledger.truncated" class="text-consoleWarning">…</span> {{ asset.symbol }}.</template></p></td></tr>
                  <tr v-else-if="asset.view.reason"><td colspan="3" class="px-4 pb-3 text-xs leading-[1.5] text-consoleTextDim">{{ asset.view.reason }}</td></tr>
                  <tr v-else><td colspan="3" class="h-2"></td></tr>
                </template></tbody>
              </table>
            </div>
          </section>
        </div>
        <div class="mb-2 mt-4 flex flex-wrap items-baseline gap-x-3"><h2 class="text-[15px] font-semibold">Not yet payable</h2><p class="text-xs text-consoleTextFaint">Two populations at two sets of addresses. Never added to Payable now, or to each other.</p></div>
        <div class="overflow-x-auto rounded-md border border-consoleLineStrong bg-consoleSurface">
          <table class="w-full text-[13px]">
            <thead><tr class="bg-consoleRaised text-xs uppercase tracking-[0.04em] text-consoleTextDim"><th scope="col" class="px-3 py-2 text-left font-semibold">Chain</th><th scope="col" class="px-3 py-2 text-right font-semibold">Arriving — pending at treasury</th><th scope="col" class="px-3 py-2 text-right font-semibold">Unswept — deposit wallets</th><th scope="col" class="px-3 py-2 text-left font-semibold">Excluded from unswept</th></tr></thead>
            <tbody>
              <tr v-for="card in activeCards" :key="card.blockchainId" class="border-t border-consoleLine align-top">
                <td class="px-3 py-2"><component :is="chainHref(card.blockchainId) ? 'a' : 'span'" :href="chainHref(card.blockchainId)" class="border-b border-consoleLineStrong">{{ card.chainName }} {{ card.network }}</component></td>
                <td class="px-3 py-2 text-right"><template v-if="!card.sharedReason"><div v-for="amount in card.pending" :key="amount.key" class="console-figure" :title="amount.exact">{{ amount.text }}<span v-if="amount.truncated" class="text-consoleWarning">…</span> <span class="font-sans text-consoleTextDim">{{ amount.symbol }}</span></div><span v-if="!card.pending.length" class="text-consoleTextDim">nothing pending observed</span></template><span v-else class="text-consoleNegative">withheld</span></td>
                <td class="px-3 py-2 text-right"><template v-if="!card.sharedReason && operations?.deposits.status === 'ok'"><div v-for="amount in unsweptFor(card.blockchainId)" :key="amount.key" class="console-figure" :title="amount.exact">{{ amount.text }}<span v-if="amount.truncated" class="text-consoleWarning">…</span> <span class="font-sans text-consoleTextDim">{{ amount.symbol }}</span></div><span v-if="!unsweptFor(card.blockchainId).length" class="text-consoleTextDim">nothing seen yet</span></template><span v-else class="text-consoleTextDim">{{ card.sharedReason ? 'withheld' : sourceLabel(operations?.deposits) }}</span></td>
                <td class="px-3 py-2 text-consoleTextDim"><span v-if="card.sharedReason">This chain's figures are withheld.</span><span v-else-if="operations?.deposits.counts_status !== 'ok'">{{ operations?.deposits.counts_reason || operationsError || 'Deposit-wallet history not read yet.' }}</span><span v-else-if="excludedCount(card.blockchainId) !== '0'" class="text-consoleWarning">{{ excludedCount(card.blockchainId) }} wallets — history incomplete, not swept</span><span v-else>none — active deposit wallets have completed history</span></td>
              </tr>
              <tr v-if="!activeCards.length"><td colspan="4" class="px-3 py-3 text-consoleTextDim">No observed chain data is available.</td></tr>
            </tbody>
          </table>
        </div>
        <template v-if="workItems.length || unavailableSources.length || operationsError || !operations">
          <div class="mb-2 mt-4 flex flex-wrap items-baseline gap-x-3"><h2 class="text-[15px] font-semibold">Stuck work</h2><p class="text-xs text-consoleTextFaint">Oldest recorded activity first. Withdrawals: 30 min; reconciliation: 5 min. Missing sources stay unknown.</p><button v-if="workItems.length > 5" type="button" class="ml-auto text-[13px] text-consoleLink hover:underline" :aria-expanded="showAllWork" @click="showAllWork = !showAllWork">{{ showAllWork ? 'Show oldest 5' : `Show all ${workItems.length} items` }}</button><a v-if="can(coreStore.adminUser, 'withdrawals:list')" href="/admin/resource/withdrawals" class="text-[13px] text-consoleLink hover:underline">Open payout queue</a></div>
          <div class="overflow-x-auto rounded-md border border-consoleLineStrong bg-consoleSurface">
            <table class="w-full text-[13px]">
              <thead><tr class="bg-consoleRaised text-xs uppercase tracking-[0.04em] text-consoleTextDim"><th v-for="column in workColumns" :key="column.key" scope="col" class="text-left font-semibold" :aria-sort="workSort === column.key ? (workDescending ? 'descending' : 'ascending') : 'none'"><button type="button" class="flex min-h-8 w-full items-center gap-2 px-3 py-2 text-left uppercase" @click="sortWork(column.key)">{{ column.label }}<span v-if="workSort === column.key" class="text-consoleLink" aria-hidden="true">{{ workDescending ? '↓' : '↑' }}</span></button></th><th scope="col" class="px-3 py-2 text-left font-semibold">State</th><th scope="col" class="px-3 py-2 text-left font-semibold">What is waiting</th></tr></thead>
              <tbody>
                <tr v-for="item in visibleWork" :key="`${item.resource}:${item.id}`" class="border-t border-consoleLine align-top"><td class="console-figure whitespace-nowrap px-3 py-2 font-medium text-consoleWarning" :title="item.since ? formatConsoleDateTime(item.since) : undefined">{{ item.since ? relativeAge(item.since, now) : 'unknown' }}</td><td class="px-3 py-2"><component :is="item.href ? 'a' : 'span'" :href="item.href" class="console-figure border-b border-consoleLineStrong" :title="item.id">{{ item.label }}</component></td><td class="px-3 py-2 text-consoleTextDim">{{ item.chain }}</td><td class="px-3 py-2"><span class="inline-flex whitespace-nowrap rounded-full border px-2 text-xs leading-5" :class="TONES[item.tone].pill">{{ item.state }}</span></td><td class="px-3 py-2 text-consoleTextDim">{{ item.detail }}<details v-if="item.error" class="mt-1 max-w-xl"><summary class="cursor-pointer text-consoleLink">Last error</summary><p class="mt-1 break-words text-xs">{{ item.error }}</p></details></td></tr>
                <tr v-for="source in unavailableSources" :key="source.label" class="border-t border-consoleLine align-top"><td class="px-3 py-2 text-consoleTextDim">not queried</td><td class="px-3 py-2">{{ source.label }}</td><td class="px-3 py-2 text-consoleTextDim">—</td><td class="px-3 py-2"><span class="whitespace-nowrap rounded-full border px-2 text-xs leading-5" :class="TONES.neutral.pill">{{ source.labelState }}</span></td><td class="px-3 py-2 text-consoleTextDim">{{ source.reason }}</td></tr>
                <tr v-if="operationsError || !operations"><td colspan="5" class="px-3 py-3 text-consoleTextDim">{{ operationsError || 'Reading operational evidence…' }}</td></tr>
              </tbody>
            </table>
          </div>
        </template>
        <div class="mb-2 mt-4 flex flex-wrap items-baseline gap-x-3"><h2 class="text-[15px] font-semibold">Chain readiness</h2><p class="text-xs text-consoleTextFaint">Scan freshness and lag are different facts: a recent scan may still be behind the head.</p></div>
        <div class="divide-y divide-consoleLine rounded-md border border-consoleLineStrong bg-consoleSurface px-4">
          <div v-for="card in readinessCards" :key="card.blockchainId" class="flex flex-wrap items-baseline gap-x-4 gap-y-1 py-2 text-[13px]"><component :is="chainHref(card.blockchainId) ? 'a' : 'span'" :href="chainHref(card.blockchainId)" class="w-44 shrink-0 font-medium">{{ card.chainName }} {{ card.network }}</component><span class="text-consoleTextDim"><template v-if="card.scannedAt">scanned <span class="console-figure">{{ card.scanned }}</span> ({{ relativeAge(card.scannedAt, now) }}) · {{ card.lag ? `${card.lag} blocks behind` : 'at head' }} · </template><template v-else>no successful observation · </template><span v-if="!card.composed" class="font-medium">no canonical checkpoint</span><span v-else-if="card.halted" class="font-semibold text-consoleNegative">HALTED — {{ card.haltReason || 'no reason recorded' }}</span><span v-else-if="card.history !== 'completed'" class="font-semibold text-consoleWarning">{{ card.scannedAt ? 'SCANNING, NOT SWEEPING' : 'NOT READY' }} (history: {{ card.history || 'unknown' }})</span><template v-else>history: completed · sweep: {{ card.sweepEnabled === null ? 'not observed' : card.sweepEnabled ? 'on' : 'off' }}</template><span v-if="card.stale" class="font-medium text-consoleWarning"> · scanner stale</span><span v-if="operations?.deposits.counts_status === 'ok' && excludedCount(card.blockchainId) !== '0'" class="text-consoleWarning"> · {{ excludedCount(card.blockchainId) }} deposit wallets: history incomplete, not swept</span></span></div>
        </div>
      </template>
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import { useRouter } from "vue-router";
import { useCoreStore } from "@/stores/core";
import { useUserStore } from "@/stores/user";
import { can, permissionsOf } from "./can";
import { formatAssetAmount, isNonZeroExactDecimal, canonicalExactDecimal } from "./exactDecimal";
import { formatConsoleDateTime } from "./consoleDate";
import { shortAddress } from "./addressDisplay";
import { chainHue } from "./chainHue";
import { reconcile, unattributedShare, treasuryExplorerUrl, overviewUsd, type LedgerRow } from "./overviewReconcile";
import { TONES, type ConsoleTone } from "./consoleTone";
import type { Rate } from "./rates";

const coreStore = useCoreStore();
const userStore = useUserStore();
const router = useRouter();
const mayRead = computed(() => can(coreStore.adminUser, "wallets:show"));
const noPermissions = computed(() => coreStore.adminUser !== null && permissionsOf(coreStore.adminUser).size === 0);
const roleName = computed(() => String(coreStore.adminUser?.dbUser?.role ?? 'your assigned role'));
async function signOut() { await userStore.logout(); await router.push({ name: 'login' }); }

type TreasuryApiRow = {
  blockchain_id: string; chain_name: string; chain_code: string; network: string;
  wallet_id: string | null; address: string | null; explorer_url: string | null;
  chain_asset_id: string | null; coin_code: string | null; symbol: string | null;
  asset_name: string | null; standard: string | null; confirmed_amount: string | null;
  pending_amount: string | null; history_sync_status: string | null; history_complete: boolean | null;
  treasury_history_sync_status: string | null; sweep_enabled: boolean | null;
};
type CheckpointRow = { blockchain_id: string; last_successful_scan_at: string | null; scanner_lag: string | null; scanner_stale: boolean; halted_at: string | null; halt_reason: string | null };
type Source<T> = { status: 'ok' | 'not_permitted' | 'unavailable'; rows: T[]; reason?: string };
type OperationRow = { id: string; blockchain_id: string | null; chain_name: string; network: string; status: string; waiting_since: string | null; age_basis: string; amount?: string; chain_asset_id?: string; reason_code?: string; failure_code?: string; task_name?: string; consecutive_failures?: number; cycle_delay_seconds?: number; timeout_seconds?: number; last_error?: string };
type Operations = {
  deposits: Source<{ blockchain_id: string; chain_asset_id: string; symbol: string; unswept_amount: string }> & { counts: { blockchain_id: string; active_wallets: string; incomplete_wallets: string }[] | null; counts_status: string; counts_reason?: string };
  withdrawals: Source<OperationRow>; reconciliation: Source<OperationRow>; history: Source<OperationRow>; lanes: Source<OperationRow>; sweeps?: Source<OperationRow>;
};
const treasuries = ref<TreasuryApiRow[]>([]);
const checkpoints = ref<CheckpointRow[]>([]);
const ledgers = ref<Record<string, Record<string, LedgerRow>>>({});
const rates = ref<Rate[] | null>(null);
const ratesError = ref('rates not read yet');
const operations = ref<Operations | null>(null);
const operationsError = ref('');
const loading = ref(false);
const loadError = ref('');
const now = ref(Date.now());
const lastRead = ref<number | null>(null);

function relativeAge(at: string, atMillis: number): string {
  const seconds = Math.round((atMillis - Date.parse(at)) / 1000);
  if (!Number.isFinite(seconds)) return 'unknown age';
  if (seconds < 60) return `${Math.max(seconds, 0)} s ago`;
  if (seconds < 3600) return `${Math.floor(seconds / 60)} min ago`;
  if (seconds < 86400) return `${Math.floor(seconds / 3600)} h ago`;
  return `${Math.floor(seconds / 86400)} d ago`;
}
function chainHref(id: string): string | undefined {
  return can(coreStore.adminUser, 'blockchains:show') ? `/admin/resource/blockchains/show/${encodeURIComponent(id)}` : undefined;
}
const cards = computed(() => {
  const groups = new Map<string, TreasuryApiRow[]>();
  for (const row of treasuries.value) groups.set(row.blockchain_id, [...(groups.get(row.blockchain_id) ?? []), row]);
  return [...groups.entries()].map(([blockchainId, rows]) => {
    const first = rows[0];
    const point = checkpoints.value.find((row) => row.blockchain_id === blockchainId);
    const scannedAt = point?.last_successful_scan_at ?? null;
    const history = first.treasury_history_sync_status ?? first.history_sync_status;
    const assets = rows.filter((row) => row.chain_asset_id).map((row) => {
      const ledger = ledgers.value[blockchainId]?.[row.chain_asset_id!] ?? null;
      const view = reconcile({ treasury: { confirmedAmount: row.confirmed_amount, historyComplete: row.history_complete, historySyncStatus: row.history_sync_status }, ledger });
      const owned = ledger && 'confirmed' in ledger ? ledger : null;
      const rate = rates.value?.find((entry) => entry.coin_code === row.coin_code);
      return {
        key: row.chain_asset_id!, symbol: row.symbol ?? '?', name: row.asset_name ?? '', standard: row.standard,
        view, formatted: formatAssetAmount(view.headline ?? '0'), ledger: owned ? formatAssetAmount(owned.confirmed) : null,
        held: owned?.held === undefined ? null : formatAssetAmount(owned.held).text,
        available: owned?.available === undefined ? null : formatAssetAmount(owned.available).text,
        shortfall: view.shortfall ? formatAssetAmount(view.shortfall) : null,
        unattributedPercent: view.shortfall && view.headline ? unattributedShare(view.headline, view.shortfall) : '',
        usd: rates.value === null ? `unvalued · ${ratesError.value}` : overviewUsd(view.headline ?? '0', rate, now.value),
      };
    });
    let sharedReason = !first.wallet_id ? 'Treasury address not resolved — figures withheld.'
      : point && !scannedAt ? 'No successful canonical scan yet — figures withheld.'
      : history !== 'completed' ? `Partial — treasury history is ${history ?? 'unknown'}, so figures are withheld and this chain will not sweep. If the history walk is stalled, run fiatless history-resume.` : '';
    if (!sharedReason && assets.length && assets.every((asset) => asset.view.withheld)) sharedReason = assets[0].view.reason ?? '';
    const tone: ConsoleTone = !point ? 'neutral' : sharedReason || point.halted_at ? 'negative' : assets.some((asset) => asset.view.shortfall) || point.scanner_stale ? 'warning' : 'neutral';
    const badge = !point ? 'NOT COMPOSED' : point.halted_at ? 'HALTED' : sharedReason ? 'NO ANSWER' : point.scanner_stale ? 'STALE' : '';
    return {
      blockchainId, chainName: first.chain_name, chainCode: first.chain_code, network: first.network,
      assets, composed: Boolean(point), scannedAt, scanned: formatConsoleDateTime(scannedAt),
      lag: point?.scanner_lag && point.scanner_lag !== '0' ? point.scanner_lag : '',
      history, sweepEnabled: first.sweep_enabled ?? null, halted: point?.halted_at, haltReason: point?.halt_reason,
      stale: point?.scanner_stale, sharedReason, tone, badge,
      compact: Boolean(point && scannedAt && !sharedReason && assets.length === 1),
      explorer: treasuryExplorerUrl(first.explorer_url, first.address, first.chain_code),
      pending: rows.filter((row) => row.chain_asset_id && isNonZeroExactDecimal(row.pending_amount)).map((row) => ({ key: row.chain_asset_id!, symbol: row.symbol, ...formatAssetAmount(row.pending_amount) })),
    };
  }).sort((a, b) => {
    const rank = (card: typeof a) => !card.composed ? 3 : card.sharedReason ? 2 : card.compact ? 0 : 1;
    return rank(a) - rank(b) || a.chainName.localeCompare(b.chainName);
  });
});
const activeCards = computed(() => cards.value.filter((card) => card.composed));
const readinessCards = computed(() => [...cards.value].sort((a, b) => a.chainName.localeCompare(b.chainName)));
const masthead = computed(() => {
  const scanned = cards.value.filter((card) => card.scannedAt);
  const oldest = [...scanned].sort((a, b) => Date.parse(a.scannedAt!) - Date.parse(b.scannedAt!))[0];
  const missing = scanned.filter((card) => !card.sharedReason).flatMap((card) => card.assets.filter((asset) => asset.view.shortfall));
  const symbols = [...new Set(missing.map((asset) => asset.symbol))];
  return { asOf: oldest ? oldest.scanned : '', age: oldest ? relativeAge(oldest.scannedAt!, now.value) : '', oldest: oldest ? `${oldest.chainName}${oldest.lag ? `, ${oldest.lag} behind` : ''}` : '', unattributed: missing.length ? `${missing.length} asset${missing.length === 1 ? '' : 's'} unattributed (${symbols.join(', ')})` : '' };
});
const screenReadAt = computed(() => lastRead.value === null ? 'not read yet' : formatConsoleDateTime(new Date(lastRead.value).toISOString()));
function sourceLabel(source?: { status: string }): string { return !source ? 'not read yet' : source.status === 'not_permitted' ? 'not permitted' : 'unavailable'; }
function unsweptFor(id: string) { return (operations.value?.deposits.rows ?? []).filter((row) => row.blockchain_id === id && isNonZeroExactDecimal(row.unswept_amount)).map((row) => ({ key: row.chain_asset_id, symbol: row.symbol, ...formatAssetAmount(row.unswept_amount) })); }
function excludedCount(id: string) { return operations.value?.deposits.counts?.find((row) => row.blockchain_id === id)?.incomplete_wallets ?? '0'; }

type WorkSort = 'age' | 'item' | 'chain';
const workColumns: { key: WorkSort; label: string }[] = [{ key: 'age', label: 'Age / evidence' }, { key: 'item', label: 'Item' }, { key: 'chain', label: 'Chain' }];
const workSort = ref<WorkSort>('age');
const showAllWork = ref(false);
const workDescending = ref(true);
function sortWork(key: WorkSort) { workDescending.value = workSort.value === key ? !workDescending.value : key === 'age'; workSort.value = key; }
const workItems = computed(() => {
  if (!operations.value) return [];
  const sources = [
    { source: operations.value.withdrawals, resource: 'withdrawals', label: 'Withdrawal' },
    { source: operations.value.reconciliation, resource: 'outbound_reconciliation_cases', label: 'Reconciliation case' },
    { source: operations.value.history, resource: 'blockchains', label: 'Treasury history' },
    { source: operations.value.lanes, resource: 'chain_sync_checkpoints', label: 'Worker' },
  ];
  return sources.flatMap(({ source, resource, label }) => (source?.rows ?? []).map((row) => {
    const symbol = treasuries.value.find((asset) => asset.chain_asset_id === row.chain_asset_id)?.symbol;
    return {
      id: row.id, label: row.task_name ?? shortAddress(row.id), resource, since: row.waiting_since, chain: `${row.chain_name} ${row.network ?? ''}`,
      state: row.status, tone: (row.status === 'failed' ? 'negative' : 'warning') as ConsoleTone,
      href: row.task_name ? (can(coreStore.adminUser, 'chain_sync_checkpoints:list') ? '/admin/resource/chain_sync_checkpoints' : undefined) : can(coreStore.adminUser, `${resource}:show`) ? `/admin/resource/${resource}/show/${encodeURIComponent(resource === 'blockchains' ? row.blockchain_id ?? '' : row.id)}` : undefined,
      error: row.last_error,
      detail: row.task_name ? `${row.consecutive_failures ? `${row.consecutive_failures} consecutive failures · ` : ''}${row.cycle_delay_seconds} s cycle. ${row.age_basis}.` : `${label}${row.amount ? ` · ${formatAssetAmount(row.amount).text} ${symbol ?? 'asset units'}` : ''}${row.reason_code || row.failure_code ? ` · ${row.reason_code || row.failure_code}` : ''}. ${row.age_basis}`,
    };
  })).sort((a, b) => {
    if (workSort.value === 'age' && Boolean(a.since) !== Boolean(b.since)) return a.since ? -1 : 1;
    const result = workSort.value === 'item' ? a.id.localeCompare(b.id) : workSort.value === 'chain' ? a.chain.localeCompare(b.chain) : (b.since ? Date.parse(b.since) : 0) - (a.since ? Date.parse(a.since) : 0);
    return workDescending.value ? -result : result;
  });
});
const visibleWork = computed(() => showAllWork.value ? workItems.value : workItems.value.slice(0, 5));
const unavailableSources = computed(() => {
  if (!operations.value) return [];
  return [
    { label: 'Withdrawals', source: operations.value.withdrawals },
    { label: 'Reconciliation', source: operations.value.reconciliation },
    { label: 'Treasury history', source: operations.value.history },
    { label: 'Worker health', source: operations.value.lanes },
    { label: 'Internal sweep backlog', source: operations.value.sweeps },
  ].filter(({ source }) => source?.status !== 'ok').map(({ label, source }) => ({ label, labelState: sourceLabel(source), reason: source?.reason ?? 'This source was not read; no backlog can be inferred.' }));
});

let refreshTimer: ReturnType<typeof setInterval>;
let clockTimer: ReturnType<typeof setInterval>;
let request: AbortController | undefined;
async function refresh() {
  if (loading.value || !mayRead.value) return;
  loading.value = true;
  request = new AbortController();
  const signal = () => AbortSignal.any([request!.signal, AbortSignal.timeout(15000)]);
  const read = async (url: string) => { const response = await fetch(url, { cache: 'no-store', signal: signal() }); if (!response.ok) throw new Error(String(response.status)); return response.json(); };
  try {
    const body = await read('/admin/api/overview/treasury');
    const nextTreasuries: TreasuryApiRow[] = Array.isArray(body.treasuries) ? body.treasuries : [];
    const nextCheckpoints: CheckpointRow[] = Array.isArray(body.checkpoints) ? body.checkpoints : [];
    const nextLedgers: Record<string, Record<string, LedgerRow>> = {};
    const networks = [...new Set(nextTreasuries.map((row) => row.blockchain_id))];
    const ratePromise = can(coreStore.adminUser, 'custom:reference.read')
      ? read('/admin/api/rates').then((value) => ({ rates: Array.isArray(value.data) ? value.data as Rate[] : null, error: 'rates unavailable' })).catch(() => ({ rates: null, error: 'rates unavailable' }))
      : Promise.resolve({ rates: null, error: 'rate access not permitted' });
    const operationPromise = read('/admin/api/overview/operations').then((value) => ({ data: value as Operations, error: '' })).catch((error) => ({ data: null, error: `Operational evidence unavailable (${error.message}).` }));
    const sweepPromise = can(coreStore.adminUser, 'blockchains:show') ? Promise.all(networks.map(async (id) => {
      try {
        const snapshot = await read(`/admin/api/sweeps/assets?network_id=${id}`);
        for (const row of nextTreasuries.filter((entry) => entry.blockchain_id === id))
          row.sweep_enabled = typeof snapshot.lane_enabled === 'boolean' ? snapshot.lane_enabled : null;
      } catch { /* An unread gate stays unknown. */ }
    })) : Promise.resolve();
    await Promise.all(networks.map(async (id) => {
      nextLedgers[id] = {};
      try {
        const payload = await read(`/admin/api/overview/ledger?network_id=${id}`);
        if (!Array.isArray(payload.balances)) throw new Error('invalid balance response');
        for (const entry of payload.balances) nextLedgers[id][entry.asset_id] = { confirmed: canonicalExactDecimal(entry.confirmed), held: entry.held === undefined ? undefined : canonicalExactDecimal(entry.held), available: entry.available === undefined ? undefined : canonicalExactDecimal(entry.available), spendable: entry.spendable };
      } catch (cause) {
        const why = cause instanceof Error ? cause.message : 'unreachable';
        for (const row of nextTreasuries.filter((row) => row.blockchain_id === id)) if (row.chain_asset_id) nextLedgers[id][row.chain_asset_id] = { error: why };
      }
    }));
    const [nextRates, nextOperations] = await Promise.all([ratePromise, operationPromise, sweepPromise]);
    // Publish together: a comparison never uses last refresh's ledger.
    treasuries.value = nextTreasuries; checkpoints.value = nextCheckpoints;
    ledgers.value = nextLedgers;
    rates.value = nextRates.rates; ratesError.value = nextRates.error;
    operations.value = nextOperations.data; operationsError.value = nextOperations.error;
    lastRead.value = Date.now(); loadError.value = '';
  } catch (cause) {
    loadError.value = `Could not read treasury balances (${cause instanceof Error ? cause.message : 'unavailable'}). Previous figures retain their original timestamps.`;
  } finally { now.value = Date.now(); loading.value = false; }
}
onMounted(() => { void refresh(); refreshTimer = setInterval(() => void refresh(), 30000); clockTimer = setInterval(() => { now.value = Date.now(); }, 1000); });
onBeforeUnmount(() => { clearInterval(refreshTimer); clearInterval(clockTimer); request?.abort(); });
</script>
