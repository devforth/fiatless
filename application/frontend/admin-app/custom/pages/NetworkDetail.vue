<template>
  <main class="console-page" :aria-busy="!network && !error">
    <!-- The name with its dot is the page's h1, in the top bar with the page's buttons; until the bar mounts they render here. -->
    <Teleport :key="`title-${ready}`" defer :to="`#${TOP_TITLE_ID}`" :disabled="!ready">
      <h1 class="console-title flex items-center gap-2.5">
        <ChainDot v-if="network" :chain="network.name" /><span class="min-w-0 truncate">{{ title }}</span>
      </h1>
    </Teleport>
    <Teleport
      v-if="network && (canReceive || maySweep)"
      :key="`actions-${ready}`"
      defer
      :to="`#${TOP_ACTIONS_ID}`"
      :disabled="!ready"
    >
      <div class="console-page-actions">
        <span v-if="sweepNow" class="network-last s-muted whitespace-nowrap text-sm">{{ sweepLine }}</span>
        <!-- A Dialog's trigger is w-full: the span keeps it to the button. -->
        <span v-if="sweepNow" class="inline-flex"
          ><SweepNow :record="{ id, name: title }" :admin-user="user" @opened="refresh('sweep')"
        /></span>
        <AutoSweep :network-id="id" :admin-user="user" :state="sweep" @changed="refresh('sweep')" />
        <a v-if="canReceive" :href="`${CONSOLE_BASE_URL}/receive?network=${encodeURIComponent(id)}`" class="s-btn">
          <Icon name="download" class="network-receive-icon" />
          Receive
        </a>
      </div>
    </Teleport>

    <div class="console-stack">
      <p v-if="error" role="alert" class="s-bad m-0">{{ error }}</p>
      <template v-if="network">
        <LiveUpdates :topics="['sync']" @change="refresh('status')" />
        <LiveUpdates
          :topics="['sweeps']"
          @change="
            refresh('sweep');
            refresh('keys');
          "
        />
        <LiveUpdates
          :topics="['balances']"
          @change="
            refresh('custody');
            refresh('incidents');
            refresh('attention');
          "
        />
        <LiveUpdates
          :topics="['payouts', 'cases']"
          @change="
            refresh('attention');
            refresh('cases');
          "
        />
        <p v-for="(message, part) in warnings" :key="part" role="alert" class="s-bad m-0">{{ message }}</p>
        <TreasuryBindingBanner
          v-if="canBalances"
          :bindings="binding ? [binding] : []"
          :names="{ [id]: title }"
          :may-rebind="can(user, REBIND_DOOR)"
          :show-network="false"
          title-id="network-halt"
          @rebound="
            refresh('binding');
            refresh('custody');
          "
        />
        <p
          v-if="canBalances && binding?.treasury_used_before"
          role="status"
          class="m-0 flex flex-wrap items-center gap-2"
        >
          <StatusMark tone="warn" word="Used before Fiatless" strong />
          <span>{{ TREASURY_USED_BEFORE }}</span>
        </p>

        <section v-if="canBalances" aria-labelledby="network-custody" class="s-tiles">
          <div class="s-tile flex-[1_1_300px]">
            <div class="flex min-h-[28px] items-center justify-between gap-4">
              <h2 id="network-custody" class="s-label">In custody</h2>
              <p v-if="mark" class="m-0">
                <StatusMark :tone="mark.tone" :word="mark.word" :quiet="mark.quiet" strong />
              </p>
            </div>
            <p class="s-figure">
              {{ hero.total }}<NoteMark v-if="hero.note" :text="hero.note" label="About this total" />
            </p>
            <p v-if="hero.helper" class="s-helper">{{ hero.helper }}</p>
            <dl class="s-pairs">
              <div>
                <dt>In customer addresses</dt>
                <dd>{{ hero.deposits }}</dd>
              </div>
            </dl>
          </div>
          <StepChart
            class="flex-[3_1_420px]"
            title-id="network-chart"
            title="Treasury"
            :chart="chart"
            :empty="holdingsError || (series && !series.values.length ? 'No daily price yet' : undefined)"
            :show-change="false"
            :total="series?.shown[series.shown.length - 1] ?? ''"
            :axis-text="axisAmount"
            :days="series?.days ?? []"
            :helper="single ? 'UTC days' : 'UTC days · closing prices'"
            :marks="treasuryMarks"
            :marks-label="`Treasury per ${unitOf(treasuryGroups, series?.days.length ?? 0)}, past ${series?.days.length ?? 0} days. Left and right arrows move between ${unitOf(treasuryGroups, series?.days.length ?? 0)}s, Enter opens the ${unitOf(treasuryGroups, series?.days.length ?? 0)}.`"
            @plot-width="treasuryPlot = $event"
          >
            <template #controls>
              <div class="flex flex-wrap gap-2">
                <Segmented v-model="range" label="Range" :options="RANGE_OPTIONS" />
                <Segmented v-if="assetChoices.length" v-model="picked" label="Asset" :options="assetChoices" />
              </div>
            </template>
          </StepChart>
        </section>
        <FlowBars
          v-if="canBalances"
          title-id="network-flow"
          title="In and out"
          :chart="flow"
          :empty="flowEmpty"
          :totals="flowTotals"
          :axis-text="lens === 'n' ? String : axisAmount"
          :days="flowDaysRead?.days ?? []"
          :helper="`UTC days · confirmed only${single || lens === 'n' ? '' : ' · each one at its own rate'}`"
          :marks="flowMarks"
          :marks-label="`In and out per ${unitOf(flowGroups, flowDaysRead?.days.length ?? 0)}, past ${flowDaysRead?.days.length ?? 0} days. Arrows move between ${unitOf(flowGroups, flowDaysRead?.days.length ?? 0)}s and between in and out, Enter opens the records.`"
          @plot-width="flowPlot = $event"
        >
          <template #controls>
            <Segmented v-model="lens" label="Bars show" :options="LENS_OPTIONS" />
          </template>
        </FlowBars>

        <section
          v-if="lines.length || incidents.length || leftBehind.length || planLines.length"
          aria-labelledby="network-attention"
        >
          <h2 id="network-attention" class="sr-only">Needs attention</h2>
          <ul role="list" class="s-lines">
            <AttentionLine
              v-for="plan in planLines"
              :key="plan.key"
              :what="plan.what"
              :short="plan.short"
              :detail="plan.detail"
              :href="plan.href"
            >
              <button
                v-if="mayCheckPlan"
                type="button"
                class="s-btn"
                :disabled="plan.asked || checking"
                @click="askPlan"
              >
                {{ plan.asked ? "Check asked" : "Check again" }}<span class="sr-only"> the node plan</span>
              </button>
              <p v-if="planError" role="alert" class="s-bad m-0">{{ planError }}</p>
            </AttentionLine>
            <AttentionLine v-for="left in leftBehind" :key="left.key" :what="left.what" :detail="LEFT_BEHIND_STEP" />
            <AttentionLine
              v-for="line in lines"
              :key="line.key"
              :what="line.what"
              :short="line.short"
              :detail="line.detail"
              :href="line.href"
              :tone="line.tone"
            >
              <a v-if="line.topUp" :href="`${CONSOLE_BASE_URL}${line.topUp}`" class="s-btn s-btn-primary">Top up</a>
              <p v-else-if="line.topUp === null" class="s-muted m-0">{{ ASK_TO_TOP_UP }}</p>
              <button
                v-else-if="line.count?.offer"
                type="button"
                class="s-btn"
                @click="counter?.open(line.count.asset)"
              >
                {{ line.count.offer === "start" ? "Start counting…" : "Count…" }}
              </button>
              <ReasonDoor
                v-else-if="line.key === 'halted' && can(user, CLEAR_HALT_DOOR)"
                label="Clear halt"
                title="Clear the halt?"
                :facts="haltFacts"
                :path="`/networks/${encodeURIComponent(id)}/clear-halt`"
                confirm="Clear halt"
                done="Halt cleared"
                note="The scanner reads the block it stopped at again. If what stopped it is still there, it halts again."
                @toggle="decide"
              />
              <ReasonDoor
                v-else-if="line.skip && can(user, SKIP_UNREADABLE_DOOR)"
                label="Skip…"
                title="Skip this transaction?"
                :facts="[
                  { k: 'Transaction', v: line.skip.transaction, href: line.href },
                  { k: 'Block', v: chainPosition(line.skip.position) },
                ]"
                :path="`/networks/${encodeURIComponent(id)}/skip-unreadable`"
                :body="{
                  block: line.skip.block,
                  transaction: line.skip.transaction,
                  nothing_left_own_addresses: looked,
                }"
                :unready="!looked"
                confirm="Skip"
                done="Transaction skipped"
                :note="SKIP_NOTE"
                @toggle="decide"
              >
                <label class="case-dialog-check">
                  <input v-model="looked" type="checkbox" class="h-5 w-5 flex-none" />
                  <span>I looked it up in a block explorer: the money did not leave any of my addresses</span>
                </label>
              </ReasonDoor>
              <ReasonDoor
                v-else-if="line.key === 'history' && can(user, RETRY_HISTORY_DOOR)"
                label="Retry"
                title="Read the treasury's history again?"
                :facts="historyFacts(history?.failure_code, history?.failure_message)"
                :path="`/wallets/${encodeURIComponent(String(history?.id))}/resume-history`"
                confirm="Retry"
                done="Reading again"
                :note="RETRY_NOTE"
                @toggle="decide"
              />
            </AttentionLine>
            <TreasuryIncidents :incidents="incidents" :show-network="false" @acknowledged="refresh('incidents')" />
          </ul>
        </section>
        <TreasuryCount ref="counter" :network-id="id" @counted="refresh('custody')" @changed="refresh('custody')" />

        <section class="s-card" aria-labelledby="network-details">
          <h2 id="network-details" class="m-0 text-sm">
            <button
              type="button"
              class="s-row flex items-center justify-between gap-4 font-semibold"
              :class="more ? 'rounded-t-[10px]' : 'rounded-[10px]'"
              :aria-expanded="more ? 'true' : 'false'"
              aria-controls="network-more"
              @click="more = !more"
            >
              <span>Details</span>
              <Icon :name="more ? 'up' : 'down'" class="flex-none" style="color: #9aa7b4" />
            </button>
          </h2>
          <div v-if="more" id="network-more" class="network-panel">
            <!-- Assets first, then one row of how the network runs, then what only an engineer reads, folded. -->
            <AssetsPanel
              v-if="can(user, 'blockchains:show')"
              :network-id="id"
              :admin-user="user"
              :sweep="sweep"
              :treasury="assetFiguresById"
              @changed="refresh('sweep')"
            />

            <h3 class="sr-only">Status</h3>
            <dl class="network-status">
              <div>
                <dt>Scanner</dt>
                <dd>{{ scanner }}</dd>
              </div>
              <div>
                <dt>Last block</dt>
                <dd>{{ lastBlock(checkpoint) }}</dd>
              </div>
              <div>
                <dt>Confirmations</dt>
                <dd class="network-wrap">
                  {{ rule === null ? "No rule: deposits on this network cannot be credited." : confirmationsText(rule)
                  }}<ConfirmationRule
                    v-if="rule"
                    :network-id="id"
                    :rule="rule"
                    :admin-user="user"
                    @changed="
                      refresh('rule');
                      refresh('ruleHead');
                    "
                  />
                </dd>
              </div>
              <div v-if="fees.read && (fees.policy || network.network === 'EVM')">
                <dt>Fee limits</dt>
                <dd class="network-wrap">
                  {{ feeLimitsText(fees.policy, symbol)
                  }}<span class="inline-flex"
                    ><FeeLimits
                      :network-id="id"
                      :symbol="symbol"
                      :policy="fees.policy"
                      :admin-user="user"
                      @changed="refresh('fees')"
                  /></span>
                </dd>
              </div>
              <div v-if="history">
                <dt>Deposit index</dt>
                <dd class="network-wrap">
                  {{ history.last_index
                  }}<ReasonDoor
                    v-if="can(user, REBIND_DOOR)"
                    as="link"
                    label="Raise…"
                    title="Raise the deposit index?"
                    :facts="[{ k: 'Now', v: String(history.last_index) }]"
                    :path="`/networks/${encodeURIComponent(id)}/deposit-index`"
                    :body="{ index: Number(raiseTo) }"
                    :unready="!/^\d+$/.test(raiseTo) || Number(raiseTo) <= Number(history.last_index)"
                    confirm="Raise"
                    done="Deposit index raised"
                    note="The next customer address is handed out above this index, on every network of the same seed. It cannot be lowered again."
                    @toggle="decide"
                  >
                    <template #choice>
                      <label class="block">
                        <span class="s-muted mb-1 block">Highest index used</span>
                        <input
                          v-model.trim="raiseTo"
                          class="s-field"
                          type="text"
                          inputmode="numeric"
                          autocomplete="off"
                          autofocus
                        />
                      </label>
                    </template>
                  </ReasonDoor>
                </dd>
              </div>
              <div v-if="sweep">
                <dt>Sweeping</dt>
                <dd>{{ sweepingText(sweep) }}</dd>
              </div>
              <div v-if="sweep">
                <dt>Last sweep</dt>
                <dd>{{ sweep.last_sweep_at ? agoText(sweep.last_sweep_at, now) : "Never" }}</dd>
              </div>
              <div v-if="waiting">
                <dt>Waiting</dt>
                <dd>{{ waiting }}</dd>
              </div>
              <div v-if="casesRead">
                <dt>Open cases</dt>
                <dd>{{ openCases }}</dd>
              </div>
            </dl>
            <!-- A failing task in words and when; its own text (task id, node URL, error) behind Details. -->
            <ul v-if="lanes.length" role="list" class="network-lanes">
              <li v-for="lane in lanes" :key="String(lane.task_name)">
                <span class="s-warn">{{ taskFailure(lane).line }}</span>
                <details class="network-raw">
                  <summary>
                    Details<span class="sr-only"> of {{ taskFailure(lane).line }}</span>
                  </summary>
                  <code><DocsText :text="taskFailure(lane).raw" /></code>
                </details>
              </li>
            </ul>

            <SweepPanel v-if="can(user, 'blockchains:show')" :network-id="id" />

            <div class="network-links">
              <a
                v-if="can(user, 'wallet_transactions:list')"
                :href="transactionsHref({ blockchain_id: id })"
                class="s-link"
              >
                Transactions
                <Icon name="chevron" />
              </a>
            </div>

            <h3 class="m-0 text-sm">
              <button
                type="button"
                class="s-row network-technical flex items-center justify-between gap-4 font-semibold"
                :aria-expanded="technical ? 'true' : 'false'"
                aria-controls="network-technical"
                @click="technical = !technical"
              >
                <span>Technical</span>
                <Icon :name="technical ? 'up' : 'down'" class="flex-none" style="color: #9aa7b4" />
              </button>
            </h3>
            <div v-if="technical" id="network-technical">
              <h4 class="network-sub">Sync</h4>
              <dl class="network-grid">
                <div v-for="[label, value] in syncRows" :key="label">
                  <dt>{{ label }}</dt>
                  <dd class="break-all">{{ value }}</dd>
                </div>
                <div v-if="history">
                  <dt>Treasury history</dt>
                  <dd class="break-words">
                    {{ historyText(history.status, history.failure_code)
                    }}{{ history.retry_error ? `. Retrying: ${history.retry_error}` : "" }}
                  </dd>
                </div>
              </dl>

              <template v-if="ruleHead">
                <h4 class="network-sub">Confirmations</h4>
                <dl class="network-grid">
                  <div>
                    <dt>Version</dt>
                    <dd>{{ ruleHead.policy_version }}</dd>
                  </div>
                  <div>
                    <dt>Activated by</dt>
                    <dd class="break-words">{{ ruleHead.created_by || "—" }}</dd>
                  </div>
                  <div>
                    <dt>Activated at</dt>
                    <dd>{{ formatConsoleDateTime(ruleHead.activated_at) || "—" }}</dd>
                  </div>
                  <div>
                    <dt>Reason</dt>
                    <dd class="whitespace-pre-wrap break-words py-3">{{ ruleHead.change_reason || "—" }}</dd>
                  </div>
                  <div>
                    <dt>Policy ID</dt>
                    <dd class="break-all">{{ ruleHead.policy_id }}</dd>
                  </div>
                </dl>
              </template>

              <h4 class="network-sub">Identifiers</h4>
              <dl class="network-grid">
                <div>
                  <dt>Network ID</dt>
                  <dd class="break-all">{{ network.id }}</dd>
                </div>
                <div>
                  <dt>Registered</dt>
                  <dd>{{ formatConsoleDateTime(network.created_at) }}</dd>
                </div>
                <div>
                  <dt>Explorer</dt>
                  <dd>
                    <a
                      v-if="explorerHome"
                      :href="explorerHome.href"
                      target="_blank"
                      rel="noopener noreferrer"
                      class="s-link"
                      >{{ explorerHome.hostname }}</a><template v-else>{{ network.explorer_url || "—" }}</template>
                  </dd>
                </div>
                <div>
                  <dt>Chain family</dt>
                  <dd>
                    <a
                      v-if="familyId && can(user, 'chains:show')"
                      :href="`${CONSOLE_BASE_URL}/resource/chains/show/${encodeURIComponent(familyId)}`"
                      class="s-link"
                      >{{ familyLabel }}</a><template v-else>{{ familyLabel }}</template>
                  </dd>
                </div>
                <div v-if="binding?.last_rebind">
                  <dt>Re-bound</dt>
                  <dd :title="binding.last_rebind.previous_address ?? undefined">
                    {{ formatConsoleDateTime(binding.last_rebind.at)
                    }}<template v-if="binding.last_rebind.previous_address">
                      · from {{ shortAddress(binding.last_rebind.previous_address) }}</template
                    >
                  </dd>
                </div>
                <div v-if="treasury?.address">
                  <dt>Treasury</dt>
                  <dd :title="treasury.address">
                    <a v-if="treasuryHref" :href="treasuryHref" class="s-link">{{
                      shortAddress(treasury.address)
                    }}</a><template v-else>{{ shortAddress(treasury.address) }}</template
                    ><a
                      v-if="explorerHref"
                      :href="explorerHref"
                      target="_blank"
                      rel="noopener noreferrer"
                      aria-label="Open in explorer (new tab)"
                      class="s-link min-w-[44px] justify-center"
                      >↗</a
                    >
                  </dd>
                </div>
              </dl>
              <div v-if="checkpoint && can(user, 'chain_sync_checkpoints:show')" class="network-links">
                <a
                  :href="`${CONSOLE_BASE_URL}/resource/chain_sync_checkpoints/show/${encodeURIComponent(String(checkpoint.id))}`"
                  class="s-link"
                >
                  Checkpoint
                  <Icon name="chevron" />
                </a>
              </div>
            </div>
          </div>
        </section>
      </template>
    </div>
  </main>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useRoute } from "vue-router";
import { useCoreStore } from "@/stores/core";
import { callAdminForthApi } from "@/utils";
import { setPageTitle } from "../lib/pageTitle";
import Icon from "../components/Icon.vue";
import AssetsPanel from "../components/AssetsPanel.vue";
import SweepPanel from "../components/SweepPanel.vue";
import SweepNow from "../components/SweepNow.vue";
import AutoSweep from "../components/AutoSweep.vue";
import LiveUpdates from "../components/LiveUpdates.vue";
import TreasuryIncidents from "../components/TreasuryIncidents.vue";
import TreasuryCount from "../components/TreasuryCount.vue";
import ConfirmationRule from "../components/ConfirmationRule.vue";
import FeeLimits from "../components/FeeLimits.vue";
import { taskFailure } from "../shared/taskFailure";
import TreasuryBindingBanner from "../components/TreasuryBindingBanner.vue";
import { REBIND_DOOR, TREASURY_USED_BEFORE, type TreasuryBinding } from "../shared/treasuryBinding";
import { feeLimitsText, type FeePolicy } from "../lib/feeLimits";
import AttentionLine from "../components/AttentionLine.vue";
import DocsText from "../components/DocsText.vue";
import ReasonDoor from "../components/ReasonDoor.vue";
import {
  CLEAR_HALT_DOOR,
  RETRY_HISTORY_DOOR,
  RETRY_NOTE,
  SKIP_NOTE,
  SKIP_UNREADABLE_DOOR,
  historyFacts,
  type UnreadableTransaction,
} from "../shared/consoleDoors";
import StatusMark from "../components/StatusMark.vue";
import StepChart from "../components/StepChart.vue";
import FlowBars from "../components/FlowBars.vue";
import ChainDot from "../components/ChainDot.vue";
import NoteMark from "../components/NoteMark.vue";
import { can } from "../shared/can";
import { CONSOLE_BASE_URL, transactionsHref } from "../shared/consoleUrl";
import { formatConsoleDateTime } from "../shared/consoleDate";
import { resolveDeploymentMode, runtimeModeMeta } from "../shared/deploymentMode";
import { gapLine, lastCountText, refusalLine, stakedText, type TreasuryNetwork } from "../shared/treasuryCount";
import { shortAddress, foreignKeyOf } from "../shared/addressDisplay";
import { explorerTxUrl } from "../shared/explorerLink";
import { networkTitle } from "../shared/chainHue";
import { blockchainExplorer } from "../lib/blockchainExplorer";
import { consoleCatalog, type CatalogNetwork } from "../lib/catalogData";
import {
  chainPosition,
  explorerAddressUrl,
  fundingNote,
  historyText,
  networkStatus,
  type ChainRow,
} from "../lib/chainStatus";
import { loadSweepAssets, type SweepState } from "../shared/sweeps";
import { consoleGet, consolePost } from "../shared/api";
import { CHECK_PLAN_DOOR, checkPlanPath, readModeLine, readModesOf } from "../shared/readModes";
import {
  agoText,
  dayCloses,
  homeBalanceRows,
  pricedDays,
  treasuryDays,
  type AssetInfo,
  type CloseRow,
  type Holding,
} from "../shared/homeBalances";
import {
  KEY_MISMATCH,
  assetFigures,
  attentionLines,
  confirmationsText,
  holding,
  signedHolding,
  lastBlock,
  lastSweepText,
  networkHero,
  networkMark,
  scannerText,
  sweepingText,
  sweepWaiting,
} from "../lib/networkPage";
import { flowChart, flowDays, flowPoints, sumPoints, type FlowPoint, type FlowRow } from "../lib/flowBars";
import { stepChart } from "../lib/stepChart";
import {
  countText,
  dayCounts,
  dollarChange,
  dollars,
  flowColumns,
  listHref,
  markGroups,
  treasuryColumns,
  type Group,
} from "../lib/chartMarks";
import { addExactDecimals } from "../shared/exactDecimal";
import Segmented from "../components/Segmented.vue";
import { ASK_TO_TOP_UP, RECEIVE_KEY, type Shortfall } from "../shared/treasuryReceive";
import { TOP_ACTIONS_ID, TOP_TITLE_ID, claimTitle, onTopBar, topBarReady } from "../lib/topBar";
import type { Rate } from "../shared/rates";
import type { Incident } from "../lib/treasuryIncidents";

type Row = Record<string, any>;
type Treasury = {
  address: string | null;
  explorer_url: string | null;
  chain_code: string | null;
};
type Status = {
  checkpoints: ChainRow[];
  history: ChainRow[];
  lanes: ChainRow[] | null;
  read_modes?: unknown;
  unreadable?: (ChainRow & UnreadableTransaction)[];
};

const route = useRoute();
const core = useCoreStore();
const user = computed(() => core.adminUser);
const id = computed(() => String(route.params.id ?? ""));
const canBalances = computed(() => can(user.value, "custom:balances.read"));
const canReceive = computed(() => can(user.value, RECEIVE_KEY));
const maySweep = computed(() => can(user.value, "custom:sweeps.run"));

const network = ref<Row | null>(null);
const title = computed(() => (network.value ? networkTitle(network.value.name, network.value.network) : "Network"));
onMounted(() => setPageTitle("Network"));
watch(title, (name) => setPageTitle(name));

// The top bar: this page names itself, so the bar's own route title steps aside while it is here.
const ready = ref(topBarReady());
const offTopBar = onTopBar(() => {
  ready.value = topBarReady();
});
const release = claimTitle();

const status = ref<Status | null>(null);
// An EVM network's newest fee policy revision; one added in the settings may have none.
const fees = ref<{ read: boolean; policy: FeePolicy | null }>({ read: false, policy: null });
const symbol = computed(() => String(network.value?.symbol ?? ""));
// null: the network has no rule; undefined: it was not read.
const rule = ref<CatalogNetwork["confirmation"]>();
// Who activated the rule, when and why.
const ruleHead = ref<{
  policy_id: string;
  policy_version: number;
  created_by: string | null;
  activated_at: string | null;
  change_reason: string | null;
} | null>(null);
const sweep = ref<SweepState | null>(null);
const treasury = ref<Treasury | null>(null);
const custody = ref<TreasuryNetwork | null>(null);
const binding = ref<TreasuryBinding | null>(null);
const rates = ref<Rate[]>([]);
const catalog = ref<AssetInfo[]>([]);
const holdings = ref<{
  days: string[];
  holdings: Holding[];
  closes: CloseRow[];
  counts: { network_id: string; asset_id: string; day: string; transactions: number }[];
} | null>(null);
const flowRows = ref<{ from: string; to: string; flow: FlowRow[] } | null>(null);
const incidents = ref<Incident[]>([]);
const shortfalls = ref<Shortfall[]>([]);
const queued = ref<{ id: string; chain_asset_id: string }[]>([]);
const canTopUp = ref(false);
const openCases = ref(0);
const keyMismatches = ref<{ chain_asset_id: string | null }[]>([]);
const casesRead = ref(false);
const holdingsError = ref("");
const flowError = ref("");
const error = ref("");
const warnings = ref<Record<string, string>>({});
const more = ref(false);
const technical = ref(false);
const counter = ref<InstanceType<typeof TreasuryCount> | null>(null);
const now = ref(Date.now());
const modeMeta = computed(() => runtimeModeMeta(core.config));
const mode = computed(() => resolveDeploymentMode(modeMeta.value));

const ofNetwork = <T extends ChainRow>(rows: T[] | null | undefined) =>
  (rows ?? []).filter((row) => row.blockchain_id === id.value);
const checkpoint = computed(() => ofNetwork(status.value?.checkpoints)[0]);
// What Clear halt shows before it is pressed: when the scanner stopped and why.
const haltFacts = computed(() => [
  { k: "Halted", v: formatConsoleDateTime(checkpoint.value?.halted_at) || "—" },
  { k: "Why", v: typeof checkpoint.value?.halt_reason === "string" ? checkpoint.value.halt_reason : "Not recorded" },
]);
const history = computed(() => ofNetwork(status.value?.history)[0]);
const lanes = computed(() => ofNetwork(status.value?.lanes));
const mark = computed(() =>
  networkMark(
    status.value
      ? networkStatus(checkpoint.value, history.value?.status, now.value, history.value?.failure_code)
      : null,
    shortfalls.value.length > 0,
  ),
);
const scanner = computed(() => (status.value ? scannerText(checkpoint.value, now.value) : "—"));

// Dollars come from the same rows Home builds; one asset's network keeps its own units.
const rows = computed(() =>
  custody.value ? homeBalanceRows([custody.value], [], null, rates.value, now.value, catalog.value) : [],
);
const testnet = computed(() => mode.value === "testnet");
const hero = computed(() => networkHero(custody.value, rows.value, testnet.value));
// The charts' switches: their days, one asset in its own units or all in dollars, and in and out by amount or count.
const RANGE_OPTIONS = [
  { id: "7", label: "7 days" },
  { id: "30", label: "30 days" },
];
const LENS_OPTIONS = [
  { id: "amt", label: "Amount" },
  { id: "n", label: "Count" },
];
const range = ref("30");
const lens = ref("amt");
const picked = ref("");
const assetChoices = computed(() => {
  const assets = custody.value?.assets ?? [];
  return assets.length > 1
    ? [{ id: "", label: "All" }, ...assets.map((asset) => ({ id: asset.asset_id, label: asset.symbol }))]
    : [];
});
const single = computed(() => {
  const assets = custody.value?.assets ?? [];
  return assets.length === 1 ? assets[0] : (assets.find((asset) => asset.asset_id === picked.value) ?? null);
});
// A scale end in short: "$16.7k", or the asset's units.
const axisAmount = (value: number) => {
  const short = value >= 1000 ? `${Number((value / 1000).toPrecision(3))}k` : String(Number(value.toPrecision(3)));
  return single.value ? short : `$${short}`;
};
const amountText = (value: number) =>
  single.value
    ? `${value.toLocaleString("en-US", { maximumFractionDigits: 8 })} ${single.value.symbol}`
    : `about ${Math.round(value).toLocaleString("en-US")} dollars`;
const scaleText = computed(() =>
  single.value
    ? `in ${single.value.symbol}`
    : testnet.value
      ? "at each day's mainnet closing price"
      : "at each day's closing price",
);

// An unprovable network or an unpriced asset stays off the lines; the hero's mark names what is left out. One asset is
// charted in its own units, which need no price.
const series = computed(() => {
  const read = holdings.value;
  const own = (read?.holdings ?? []).filter((entry) => entry.network_id === id.value);
  if (!read || !own.length) return null;
  if (single.value) {
    const symbol = single.value.symbol;
    const entry = own.find((candidate) => candidate.asset_id === single.value!.asset_id);
    const amounts = entry?.provable ? entry.amounts : null;
    return amounts
      ? {
          days: read.days,
          values: amounts.map(Number),
          shown: amounts.map((amount) => holding(amount, symbol)),
          change: (from: number, to: number) => (from ? signedHolding(amounts[to], amounts[from - 1], symbol) : null),
          from: amounts.map(() => null),
        }
      : null;
  }
  const priced = pricedDays(read.days, treasuryDays(own, read.days, dayCloses(read.days, read.closes)));
  return {
    days: priced.days,
    values: priced.usd,
    shown: priced.usd.map(dollars),
    change: (from: number, to: number) => (from ? dollarChange(priced.usd[to] - priced.usd[from - 1]) : null),
    from: priced.from,
  };
});
const chart = computed(() =>
  series.value?.values.length
    ? stepChart(series.value.values, series.value.days, "the treasury", amountText, scaleText.value)
    : null,
);
const today = () => new Date().toISOString().slice(0, 10);
// Each chart's plot width, and a mark a day where each gets 44 px, else a week.
const treasuryPlot = ref(0);
const flowPlot = ref(0);
const treasuryGroups = computed(() => markGroups(series.value?.days.length ?? 0, treasuryPlot.value));
const flowGroups = computed(() => markGroups(flowDaysRead.value?.days.length ?? 0, flowPlot.value));
const unitOf = (groups: Group[], days: number) => (groups.length < days ? "week" : "day");
// A mark opens this treasury's movements in its days (of its one asset), as many as it counts.
const treasuryMarks = computed(() => {
  const drawn = series.value;
  if (!drawn?.days.length) return undefined;
  const asset = single.value?.asset_id;
  const counts = (holdings.value?.counts ?? [])
    .filter((row) => row.network_id === id.value && (!asset || row.asset_id === asset))
    .map((row) => ({ day: row.day, count: row.transactions }));
  return treasuryColumns({
    days: drawn.days,
    today: today(),
    shown: drawn.shown,
    change: drawn.change,
    carried: drawn.from,
    counts: dayCounts(drawn.days, counts),
    href: can(user.value, "wallet_transactions:list")
      ? (from, to) =>
          listHref(
            "transactions",
            { from, to },
            { network: id.value, scope: { treasury: "1", ...(asset ? { chain_asset_id: asset } : {}) } },
          )
      : null,
    groups: treasuryGroups.value,
  });
});

// One asset in its own units; several in dollars at each payment's and payout's own rate.
const flowDaysRead = computed(() => {
  if (!flowRows.value) return null;
  const days = flowDays(flowRows.value.from, flowRows.value.to);
  return { days, points: flowPoints(flowRows.value.flow, days, single.value?.asset_id ?? null) };
});
// By count, each day's bars are how many moved; by amount, what they moved.
const flowShown = (exact: string) =>
  lens.value === "n" ? exact : single.value ? holding(exact, single.value.symbol) : dollars(Number(exact));
const flow = computed(() => {
  const read = flowDaysRead.value;
  if (!read) return null;
  const points =
    lens.value === "n"
      ? read.points.map((point) => ({ ...point, in: String(point.payments), out: String(point.payouts) }))
      : read.points;
  const unit = (exact: string) =>
    lens.value === "n" ? exact : single.value ? holding(exact, single.value.symbol) : amountText(Number(exact));
  return flowChart(points, read.days, unit, today());
});
// Dollars with nothing priced, as while rates are off: what moved shows by count.
const flowEmpty = computed(
  () =>
    flowError.value ||
    (lens.value !== "n" &&
    !single.value &&
    flowDaysRead.value?.points.some((point) => point.payments + point.payouts > 0)
      ? "No prices for these days"
      : undefined),
);
// Each side's total over the bars: what moved and how many; dollars sum only what has a price.
const flowTotals = computed(() => {
  const points = flowDaysRead.value?.points ?? [];
  const sum = (pick: (point: FlowPoint) => number) => points.reduce((total, point) => total + pick(point), 0);
  const side = (label: string, noun: string, exact: string, count: number, unpriced: number) => ({
    label,
    value: lens.value === "n" ? String(count) : flowShown(exact),
    note:
      lens.value === "n"
        ? `${noun}s`
        : `${countText(count, noun)}${unpriced && !single.value ? `, ${unpriced} without a price` : ""}`,
  });
  return [
    side(
      "In",
      "payment",
      points.reduce((total, point) => addExactDecimals(total, point.in), "0"),
      sum((point) => point.payments),
      sum((point) => point.inUnpriced),
    ),
    side(
      "Out",
      "payout",
      points.reduce((total, point) => addExactDecimals(total, point.out), "0"),
      sum((point) => point.payouts),
      sum((point) => point.outUnpriced),
    ),
  ];
});
// A mark's in opens its days' confirmed payments, its out their confirmed payouts, each as many as its bars count.
const flowMarks = computed(() => {
  const read = flowDaysRead.value;
  if (!read || !flow.value) return undefined;
  const asset = single.value?.asset_id;
  const shown = (exact: string, count: number) => (lens.value === "n" ? String(count) : flowShown(exact));
  const scope: Record<string, string> = asset ? { chain_asset_id: asset } : {};
  const filters = { network: id.value, status: "confirmed", scope };
  return flowColumns({
    days: read.days,
    today: today(),
    side: (from, to) => {
      const point = sumPoints(read.points.slice(from, to + 1));
      return {
        in: { shown: shown(point.in, point.payments), count: point.payments, unpriced: point.inUnpriced },
        out: { shown: shown(point.out, point.payouts), count: point.payouts, unpriced: point.outUnpriced },
      };
    },
    // Each side opens its list only to a viewer who may list it.
    hrefs: {
      in: can(user.value, "payments:list") ? (from, to) => listHref("payments", { from, to }, filters) : null,
      out: can(user.value, "withdrawals:list") ? (from, to) => listHref("payouts", { from, to }, filters) : null,
    },
    groups: flowGroups.value,
  });
});

const lines = computed(() =>
  attentionLines({
    adminUser: user.value,
    checkpoint: checkpoint.value,
    history: history.value,
    unreadable: ofNetwork(status.value?.unreadable),
    shortfalls: shortfalls.value,
    queued: queued.value,
    canTopUp: canTopUp.value,
    coinOf: (assetId) => catalog.value.find((entry) => entry.id === assetId)?.coin_id,
    custody: custody.value,
    sweep: sweep.value,
    openCases: openCases.value,
    keyMismatches: keyMismatches.value,
    symbolOf: (assetId) => custody.value?.assets.find((asset) => asset.asset_id === assetId)?.symbol ?? "",
    hrefs: {
      payout: (payout) =>
        can(user.value, "withdrawals:show")
          ? `${CONSOLE_BASE_URL}/resource/withdrawals/show/${encodeURIComponent(payout)}`
          : "",
      payouts: `${CONSOLE_BASE_URL}/resource/withdrawals`,
      cases: (tab) => `${CONSOLE_BASE_URL}/cases?tab=${tab}`,
      transaction: (hash) => explorerTxUrl(network.value?.explorer_url, hash) ?? "",
    },
  }),
);

// Each treasury asset's row in the Assets table: no fee-reduced figure (a payout shows its own); its notes behind its mark.
const assetFiguresById = computed(() =>
  Object.fromEntries(
    (custody.value?.assets ?? []).map((asset) => {
      const gap = gapLine(asset);
      const funding = fundingNote(asset.symbol, asset.funding, custody.value?.namespace, history.value?.failure_code);
      const refusal = refusalLine(asset, formatConsoleDateTime);
      const last = lastCountText(asset, formatConsoleDateTime);
      return [
        asset.asset_id,
        assetFigures(asset, [
          ...(stakedText(asset) ? [{ text: stakedText(asset)!.text, warn: false }] : []),
          ...(refusal ? [{ text: refusal, warn: true }] : []),
          ...(gap && gap.tone === "neutral" ? [{ text: gap.text, warn: false }] : []),
          { text: funding.text, warn: funding.warn },
          ...(last ? [{ text: last, warn: false }] : []),
        ]),
      ];
    }),
  ),
);

// What the old treasury held at a re-bind stays there, outside the ledger, until it is moved here and counted.
const LEFT_BEHIND_STEP = "Move it here with the old seed, then count it.";
const leftBehind = computed(() =>
  (binding.value?.state === "bound" ? (binding.value.last_rebind?.left_behind ?? []) : []).map((left) => {
    const symbol = custody.value?.assets.find((asset) => asset.asset_id === left.chain_asset_id)?.symbol ?? "";
    return { key: left.chain_asset_id, what: `${holding(left.amount, symbol)} left at the old treasury` };
  }),
);

// A small node plan: what it leaves out, the docs section, and a door that asks the api to check the plan again.
const planLines = computed(() =>
  readModesOf(status.value?.read_modes)
    .filter((mode) => mode.blockchain_id === id.value)
    .map((mode) => readModeLine(mode, title.value)),
);
const mayCheckPlan = computed(() => can(user.value, CHECK_PLAN_DOOR));
const checking = ref(false);
const planError = ref("");
async function askPlan() {
  checking.value = true;
  planError.value = "";
  try {
    await consolePost(checkPlanPath(id.value));
    await refresh("status");
  } catch (cause) {
    planError.value = cause instanceof Error ? cause.message : "Could not ask for a check.";
  } finally {
    checking.value = false;
  }
}

const sweepNow = computed(() => maySweep.value && sweep.value?.opens_now === true);
const waiting = computed(() => sweepWaiting(sweep.value, custody.value, rows.value));
const sweepLine = computed(() =>
  [lastSweepText(sweep.value?.last_sweep_at, now.value), waiting.value && `${waiting.value} waiting`]
    .filter(Boolean)
    .join(" · "),
);

const treasuryHref = computed(() =>
  can(user.value, "wallet_transactions:list")
    ? `${CONSOLE_BASE_URL}${listHref("transactions", { from: "", to: "" }, { network: id.value, scope: { treasury: "1" } })}`
    : "",
);
const explorerHref = computed(() =>
  explorerAddressUrl(treasury.value?.explorer_url, treasury.value?.address, treasury.value?.chain_code),
);
const explorerHome = computed(() => blockchainExplorer(network.value?.explorer_url));
const familyId = computed(() => foreignKeyOf(network.value, "chain_id"));
// AdminForth prefixes hydrated foreign labels with a link glyph.
const familyLabel = computed(() =>
  String(network.value?.chain_id?.label ?? network.value?.chain_id ?? "").replace(/^🔗\s*/, ""),
);
const syncRows = computed(() => {
  const point = checkpoint.value ?? {};
  return [
    ["Chain head", chainPosition(point.observed_position)],
    ["Safe block", chainPosition(point.safe_position)],
    ["Finalized", chainPosition(point.finalized_position)],
    ["Last scan", formatConsoleDateTime(point.last_successful_scan_at) || "—"],
    ...(point.halt_reason ? [["Halt reason", String(point.halt_reason)]] : []),
  ];
});

const json = (path: `/${string}`) => consoleGet<any>(path);

async function caseCount(resourceId: string): Promise<number> {
  if (!can(user.value, `${resourceId}:list`)) return 0;
  const answer = await callAdminForthApi({
    path: "/get_resource_data",
    method: "POST",
    body: {
      source: "list",
      resourceId,
      limit: 1,
      offset: 0,
      sort: [],
      filters: [
        { field: "blockchain_id", operator: "eq", value: id.value },
        { field: "status", operator: "eq", value: "operator_attention" },
      ],
    },
  });
  if (!answer || answer.error || typeof answer.total !== "number")
    throw new Error("Could not read this network's cases.");
  return answer.total;
}

// A signal re-reads only the part it moves; a part whose read fails keeps its last good answer and says so.
const parts: Record<string, () => unknown> = {
  status: () =>
    can(user.value, "blockchains:list") &&
    json("/networks/status").then((answer) => {
      if (deciding) return;
      status.value = answer;
      now.value = Date.now();
    }),
  rule: () =>
    can(user.value, "custom:reference.read") &&
    consoleCatalog(user.value).then((found) => {
      rule.value = found.networks.find((row) => row.id === id.value)?.confirmation;
    }),
  ruleHead: () =>
    can(user.value, "confirmation_policy_heads:show") &&
    callAdminForthApi({
      path: "/get_resource_data",
      method: "POST",
      body: {
        source: "show",
        resourceId: "confirmation_policy_heads",
        limit: 1,
        offset: 0,
        sort: [],
        filters: [{ field: "blockchain_id", operator: "eq", value: id.value }],
      },
    }).then((answer) => {
      if (!answer || answer.error || !Array.isArray(answer.data)) throw new Error("confirmation_policy_heads");
      ruleHead.value = answer.data[0] ?? null;
    }),
  sweep: () =>
    can(user.value, "blockchains:show") &&
    loadSweepAssets(id.value).then((answer) => {
      sweep.value = answer;
    }),
  fees: () =>
    can(user.value, "blockchains:show") &&
    json(`/networks/${encodeURIComponent(id.value)}/fee-policy`).then((answer) => {
      fees.value = { read: true, policy: answer.policy ?? null };
    }),
  treasury: () =>
    can(user.value, "wallets:show") &&
    json(`/networks/${encodeURIComponent(id.value)}/treasury`).then((answer) => {
      treasury.value = answer;
    }),
  binding: () =>
    canBalances.value &&
    json("/treasury-bindings").then((answer) => {
      binding.value =
        (Array.isArray(answer.networks) ? answer.networks : []).find(
          (row: TreasuryBinding) => row.network_id === id.value,
        ) ?? null;
    }),
  custody: () =>
    canBalances.value &&
    json("/treasury").then((answer) => {
      custody.value = (answer.networks ?? []).find((row: TreasuryNetwork) => row.network_id === id.value) ?? null;
    }),
  prices: () =>
    can(user.value, "custom:reference.read") &&
    Promise.all([
      json("/rates").then((answer) => (Array.isArray(answer.data) ? answer.data : [])),
      consoleCatalog(user.value),
    ]).then(([found, named]) => {
      rates.value = found;
      catalog.value = named.assets;
    }),
  incidents: () =>
    canBalances.value &&
    json(`/treasury-incidents?network_id=${encodeURIComponent(id.value)}`).then((answer) => {
      incidents.value = Array.isArray(answer.incidents) ? answer.incidents : [];
    }),
  attention: () =>
    can(user.value, "withdrawals:list") &&
    json("/overview/attention").then((answer) => {
      shortfalls.value = (Array.isArray(answer.shortfalls) ? answer.shortfalls : []).filter(
        (item: Shortfall) => item.network_id === id.value,
      );
      queued.value = (Array.isArray(answer.withdrawals) ? answer.withdrawals : []).filter(
        (row: Row) => row.blockchain_id === id.value && row.status === "queued",
      );
      canTopUp.value = answer.can_top_up === true;
    }),
  // A payout's case and a sweep's alike: both are cases of a withdrawal.
  cases: () =>
    caseCount("outbound_reconciliation_cases").then((count) => {
      openCases.value = count;
      casesRead.value = true;
    }),
  // A customer address whose key derives another address is set aside, its network page says so.
  // shortcut: reads the install's 100 newest set-aside items, as Home does; filter by network in the read if more pile up.
  keys: () =>
    canBalances.value &&
    json("/set-aside-items").then((answer) => {
      keyMismatches.value = (Array.isArray(answer.items) ? answer.items : []).filter(
        (item: Row) =>
          item.blockchain_id === id.value && item.lane === "sweep_item" && item.failure_code === KEY_MISMATCH,
      );
    }),
};

const WORDS: Record<string, string> = {
  status: "Could not read the scanner.",
  rule: "Could not read the confirmations.",
  ruleHead: "Could not read who set the confirmations.",
  sweep: "Could not read sweeping.",
  fees: "Could not read the fee limits.",
  treasury: "Could not read the treasury.",
  custody: "Could not read balances.",
  prices: "Could not read prices.",
  binding: "Could not read the treasury binding.",
  incidents: "Could not read treasury incidents.",
  keys: "Could not read set-aside items.",
  attention: "Could not read payouts.",
  cases: "Could not read cases.",
};

async function refresh(part: string) {
  try {
    await parts[part]();
    delete warnings.value[part];
  } catch {
    warnings.value[part] = WORDS[part];
  }
}

// The open dialog belongs to a line the new status may drop, with the result: the page takes it once the dialog closes.
let deciding = false;
// The Skip dialog's tick, asked anew each time one opens.
const looked = ref(false);
// The index the Raise dialog asks for.
const raiseTo = ref("");
function decide(open: boolean) {
  deciding = open;
  looked.value = false;
  raiseTo.value = "";
  if (!open) void refresh("status");
}

// The charts are read on their own, again on a new range and every 5 minutes: every treasury's days, this network's flow.
watch(range, () => void readCharts());
async function readCharts() {
  if (!canBalances.value) return;
  await Promise.all([
    json(`/holdings?days=${range.value}`).then(
      (answer) => {
        holdings.value = answer;
        holdingsError.value = "";
      },
      () => {
        holdingsError.value = "Could not read the treasury's days";
      },
    ),
    json(`/networks/${encodeURIComponent(id.value)}/flow?days=${range.value}`).then(
      (answer) => {
        flowRows.value = answer;
        flowError.value = "";
      },
      () => {
        flowError.value = "Could not read the money in and out";
      },
    ),
  ]);
}

let clock: ReturnType<typeof setInterval> | undefined;
let chartTimer: ReturnType<typeof setInterval> | undefined;

async function load() {
  try {
    const answer = await callAdminForthApi({
      path: "/get_resource_data",
      method: "POST",
      body: {
        resourceId: "blockchains",
        source: "show",
        limit: 1,
        offset: 0,
        sort: [],
        filters: [{ field: "id", operator: "eq", value: id.value }],
      },
    });
    if (!answer || answer.error || !Array.isArray(answer.data) || !answer.data[0])
      throw new Error(answer?.error || "This network could not be found.");
    network.value = answer.data[0];
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : "This network could not be read.";
    return;
  }
  await Promise.all([...Object.keys(parts).map((part) => refresh(part)), readCharts()]);
}

onMounted(() => {
  void load();
  clock = setInterval(() => {
    now.value = Date.now();
  }, 30000);
  chartTimer = setInterval(() => {
    void readCharts();
  }, 300000);
});
onBeforeUnmount(() => {
  offTopBar();
  release();
  clearInterval(clock);
  clearInterval(chartTimer);
});
</script>

<style scoped>
.network-panel {
  padding: 0 4px 4px;
}
.network-grid {
  margin: 0;
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
}
.network-grid > div {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 16px;
  min-height: 44px;
  box-sizing: border-box;
  padding: 0 12px;
  border-top: 1px solid #212b35;
}
.network-grid dt {
  color: #9aa7b4;
  white-space: nowrap;
}
.network-grid dd {
  margin: 0;
  min-width: 0;
  font-weight: 600;
  text-align: right;
  font-variant-numeric: tabular-nums;
}
.network-sub {
  margin: 0;
  padding: 16px 12px 8px;
  font-size: 14px;
  line-height: 20px;
  font-weight: 600;
}
/* How the network runs: one wrapping row of label and value pairs under the Assets table. */
.network-status {
  margin: 0;
  display: flex;
  flex-wrap: wrap;
  gap: 0 24px;
  padding: 8px 12px;
  border-top: 1px solid #212b35;
}
.network-status > div {
  display: flex;
  align-items: center;
  gap: 8px;
  min-height: 44px;
}
.network-status dt {
  color: #9aa7b4;
  white-space: nowrap;
}
.network-status dd {
  margin: 0;
  font-weight: 600;
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
}
/* The fee limits run longer than a phone's row: they wrap rather than push the page wide. */
.network-status dd.network-wrap {
  white-space: normal;
}
.network-links {
  display: flex;
  flex-wrap: wrap;
  gap: 0 24px;
  padding: 0 12px;
}
.network-lanes {
  margin: 0;
  padding: 0 12px 8px;
  list-style: none;
}
.network-lanes li {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0 12px;
  min-height: 44px;
}
.network-raw summary {
  display: inline-flex;
  align-items: center;
  min-height: 44px;
  cursor: pointer;
  color: #7fb3ff;
}
/* Open, the raw text takes its own full line under the plain one. */
.network-raw[open] {
  flex-basis: 100%;
}
.network-raw code {
  display: block;
  padding-bottom: 8px;
  color: #9aa7b4;
  font-size: 12px;
  overflow-wrap: anywhere;
  white-space: normal;
}
.network-technical[class] {
  min-height: 52px;
  border-top: 1px solid #212b35;
  border-radius: 0;
}
@media (max-width: 819px) {
  .network-grid {
    grid-template-columns: minmax(0, 1fr);
  }
}
@media (max-width: 639px) {
  /* A phone's bar row keeps the buttons; the last sweep and what waits are in Details. */
  .network-last,
  .network-receive-icon {
    display: none;
  }
}
</style>
