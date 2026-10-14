<template>
  <div class="p-6 text-consoleText" :aria-busy="loading">
    <LiveUpdates :topics="['balances', 'payouts', 'transactions', 'sync']" @change="refresh" />
    <p v-if="!canBalances && !canPayouts && !canPayments" class="text-sm text-consoleTextDim">Ask an administrator for access.</p>
    <template v-else>
      <PageHeader title="Home">
        <template #actions>
          <span v-if="updatedAt" role="status" class="text-xs text-consoleTextDim">Updated <span class="console-figure">{{ updatedAt }}</span></span>
          <component :is="networksHref ? 'a' : 'span'" v-if="checkpoints.length" :href="networksHref" class="inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-xs font-semibold" :class="delayed ? TONES.warning.pill : TONES.positive.pill">
            <span class="h-1.5 w-1.5 rounded-full" :class="delayed ? TONES.warning.dot : TONES.positive.dot" aria-hidden="true"></span>{{ delayed ? `${delayed} network${delayed === 1 ? '' : 's'} delayed` : 'All networks OK' }}
          </component>
        </template>
      </PageHeader>

      <section v-if="canBalances" aria-labelledby="home-balances">
        <h2 id="home-balances" class="mb-2 text-[15px] font-semibold">Balances</h2>
        <p v-if="balanceError" role="alert" class="mb-2 text-sm text-consoleNegative">{{ balanceError }}</p>
        <div v-if="rows.length" class="overflow-x-auto rounded-md border border-consoleLineStrong bg-consoleSurface">
          <table class="w-full text-[13px]">
            <thead>
              <tr class="bg-consoleRaised text-xs uppercase tracking-[0.04em] text-consoleTextDim">
                <th scope="col" class="px-4 py-2 text-left font-semibold">Asset</th>
                <th v-for="column in COLUMNS" :key="column.label" scope="col" class="px-4 py-2 text-right font-semibold">{{ column.label }}<InfoTip :text="column.tip" /></th>
              </tr>
            </thead>
            <tbody v-for="row in rows" :key="row.key" class="border-t border-consoleLine">
              <tr class="align-top">
                <td class="px-4 py-2"><div class="font-medium">{{ row.symbol }}</div><div class="text-xs text-consoleTextFaint">{{ row.network }}</div></td>
                <td class="px-4 py-2 text-right">
                  <Amount :value="row.onChain" class="text-[15px] font-semibold" /><span v-if="row.partial" :title="PARTIAL" class="ml-1 cursor-help text-xs text-consoleTextFaint">partial</span>
                  <div v-if="row.usd" class="console-figure text-xs text-consoleTextFaint">≈ ${{ row.usd }}</div>
                  <div v-if="row.staked" :title="row.staked.title" class="console-figure text-xs text-consoleTextDim">{{ row.staked.text }}</div>
                  <div v-if="row.gap" :role="row.gap.tone === 'negative' ? 'alert' : undefined" :title="row.gap.exact ?? undefined" class="text-xs" :class="TONES[row.gap.tone].text">{{ row.gap.text }}</div>
                </td>
                <td class="px-4 py-2 text-right"><Amount :value="row.ready" /></td>
                <td class="px-4 py-2 text-right text-consoleTextDim"><Amount :value="row.arriving" /></td>
              </tr>
              <tr v-if="row.refusal"><td></td><td colspan="3" class="px-4 pb-2 text-xs" :class="TONES.warning.text">{{ row.refusal }}</td></tr>
            </tbody>
          </table>
        </div>
        <p v-else-if="!balanceError" role="status" class="text-sm text-consoleTextDim">{{ loaded ? 'No balances yet.' : 'Loading…' }}</p>
      </section>

      <section v-if="incidents.length || incidentError || setAside.length || setAsideError || attention.length || attentionError" class="mt-6" aria-labelledby="home-attention">
        <h2 id="home-attention" class="mb-2 text-[15px] font-semibold">Needs attention</h2>
        <p v-if="incidentError" role="alert" class="text-sm text-consoleNegative">{{ incidentError }}</p>
        <p v-if="setAsideError" role="alert" class="text-sm text-consoleNegative">{{ setAsideError }}</p>
        <p v-if="attentionError" role="alert" class="text-sm text-consoleNegative">{{ attentionError }}</p>
        <ul class="divide-y divide-consoleLine rounded-md border border-consoleLineStrong bg-consoleSurface">
          <TreasuryIncidents :incidents="incidents" @acknowledged="refresh" />
          <SetAsideItems :items="setAside" @returned="refresh" @changed="refresh" />
          <li v-for="item in attention" :key="item.id" class="flex flex-wrap items-center gap-x-3 gap-y-1 px-4 py-2 text-[13px]">
            <component :is="payoutHref(item.id) ? 'a' : 'span'" :href="payoutHref(item.id)" class="console-figure font-medium hover:text-consoleLink hover:underline">{{ formatAssetAmount(item.amount).text }} {{ symbolOf(item.chain_asset_id) }}</component>
            <span class="text-consoleTextDim">{{ item.chain_name }} {{ item.network }}</span>
            <span class="inline-flex items-center gap-1.5 rounded-full border px-2 text-xs leading-5" :class="withdrawalView(item).pill">{{ withdrawalView(item).label }}</span>
            <span class="text-consoleTextDim">{{ item.status === 'failed' ? withdrawalView(item).reason : waited(item.waiting_since, now) }}</span>
          </li>
        </ul>
      </section>

      <RecentTransactions v-if="canPayments" :meta="{ resourceId: 'payments', limit: 5 }" />
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import { useCoreStore } from "@/stores/core";
import PageHeader from "./PageHeader.vue";
import InfoTip from "./InfoTip.vue";
import Amount from "./Amount.vue";
import RecentTransactions from "./RecentTransactions.vue";
import LiveUpdates from "./LiveUpdates.vue";
import TreasuryIncidents from "./TreasuryIncidents.vue";
import SetAsideItems from "./SetAsideItems.vue";
import { can } from "./can";
import { runtimeCatalog } from "./catalogData";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { formatAssetAmount } from "./exactDecimal";
import { TONES } from "./consoleTone";
import { withdrawalView } from "./withdrawalState";
import { homeBalanceRows, networksDelayed, waited, type ArrivingRow, type AssetInfo, type Checkpoint, type HomeRow, type TreasuryRow } from "./homeBalances";
import { ON_CHAIN_TIP, READY_TIP, type TreasuryNetwork } from "./treasuryCount";
import type { Rate } from "./rates";

// A title, not an InfoTip: the table's overflow container would clip an InfoTip's box on the last row.
const PARTIAL = "A deposit address's history is still being read, so this may be off.";
const COLUMNS = [
  { label: "On chain", tip: ON_CHAIN_TIP },
  { label: "Ready to pay out", tip: READY_TIP },
  { label: "Arriving", tip: "Customer payments seen on chain, not yet confirmed." },
];

type Attention = Record<string, unknown> & { id: string; status: string; amount: string; chain_asset_id: string; chain_name: string; network: string; waiting_since: string | null };

const core = useCoreStore();
const canBalances = computed(() => can(core.adminUser, "custom:balances.read"));
const canPayouts = computed(() => can(core.adminUser, "withdrawals:list"));
const canPayments = computed(() => can(core.adminUser, "payments:list"));
const networksHref = computed(() => can(core.adminUser, "blockchains:list") ? `${CONSOLE_BASE_URL}/resource/blockchains` : undefined);
const payoutHref = (id: string) => can(core.adminUser, "withdrawals:show") ? `${CONSOLE_BASE_URL}/resource/withdrawals/show/${encodeURIComponent(id)}` : undefined;

const rows = ref<HomeRow[]>([]);
const checkpoints = ref<Checkpoint[]>([]);
const attention = ref<Attention[]>([]);
const incidents = ref<any[]>([]);
const setAside = ref<any[]>([]);
const balanceError = ref("");
const attentionError = ref("");
const incidentError = ref("");
const setAsideError = ref("");
const loading = ref(false);
const loaded = ref(false);
const now = ref(Date.now());
const updatedAt = ref("");
const delayed = computed(() => networksDelayed(checkpoints.value));
const symbolOf = (assetId: string) => rows.value.find((row) => row.key === assetId)?.symbol ?? "";

let request: AbortController | undefined;
let timer: ReturnType<typeof setInterval> | undefined;
let again = false;

async function readBalances(read: (url: string) => Promise<any>) {
  const reference = can(core.adminUser, "custom:reference.read");
  const [body, custody, rates, assets] = await Promise.all([
    read("/admin/api/overview/treasury"),
    read("/admin/api/treasury"),
    reference ? read("/admin/api/rates").then((value) => (Array.isArray(value.data) ? value.data : []) as Rate[]).catch(() => []) : [],
    reference ? runtimeCatalog<AssetInfo>(core.adminUser, "assets").catch(() => []) : [],
  ]);
  if (!Array.isArray(custody.networks)) throw new Error("no treasuries");
  const networks: TreasuryNetwork[] = custody.networks;
  const treasuries: TreasuryRow[] = Array.isArray(body.treasuries) ? body.treasuries : [];
  const arriving: ArrivingRow[] | null = Array.isArray(body.arriving) ? body.arriving : null;
  // Published together: a row never mixes this read with the last one.
  rows.value = homeBalanceRows(networks, treasuries, arriving, rates, Date.now(), assets);
  checkpoints.value = Array.isArray(body.checkpoints) ? body.checkpoints : [];
}

async function refresh() {
  // A change during a read may have missed it: read once more after.
  if (loading.value) { again = true; return; }
  loading.value = true;
  request = new AbortController();
  const signal = AbortSignal.any([request.signal, AbortSignal.timeout(15000)]);
  const read = async (url: string) => {
    const response = await fetch(url, { cache: "no-store", signal });
    if (!response.ok) throw new Error(String(response.status));
    return response.json();
  };
  await Promise.all([
    canBalances.value && readBalances(read).then(
      () => { balanceError.value = ""; },
      () => { balanceError.value = rows.value.length ? "Could not read balances. Showing the previous read." : "Could not read balances."; },
    ),
    canPayouts.value && read("/admin/api/overview/attention").then(
      (body) => { attention.value = Array.isArray(body.withdrawals) ? body.withdrawals : []; attentionError.value = ""; },
      () => { attentionError.value = "Could not read payouts."; },
    ),
    canBalances.value && read("/admin/api/treasury-incidents").then(
      (body) => { incidents.value = Array.isArray(body.incidents) ? body.incidents : []; incidentError.value = ""; },
      () => { incidentError.value = "Could not read treasury incidents."; },
    ),
    canBalances.value && read("/admin/api/set-aside-items").then(
      (body) => { setAside.value = Array.isArray(body.items) ? body.items : []; setAsideError.value = ""; },
      () => { setAsideError.value = "Could not read set-aside items."; },
    ),
  ]);
  now.value = Date.now();
  if (!balanceError.value && !attentionError.value && !incidentError.value && !setAsideError.value) updatedAt.value = new Intl.DateTimeFormat("en-GB", { hour: "2-digit", minute: "2-digit", hour12: false }).format(now.value);
  loading.value = false;
  loaded.value = true;
  if (again) { again = false; void refresh(); }
}

// Data arrives on change; the clock only ages the "waiting" times.
onMounted(() => { void refresh(); timer = setInterval(() => { now.value = Date.now(); }, 30000); });
onBeforeUnmount(() => { again = false; clearInterval(timer); request?.abort(); });
</script>
