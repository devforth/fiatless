<template>
  <main class="console-page" :aria-busy="loading ? 'true' : 'false'">
    <LiveUpdates :topics="['payouts', 'cases']" @change="load" />
    <!-- A top-up moves the shortfall before the lane claims the payout. -->
    <LiveUpdates v-if="shortfall" :topics="['balances']" @change="load" />
    <PageHeader
      :title="record ? referenceText(record.external_id).replace(/^—$/, 'Payout') : 'Payout'"
      :kind="record && record.external_id ? 'Payout' : ''"
    />
    <div class="console-stack">
      <p v-if="!mayRead" role="alert" class="s-card s-muted payout-ask">Your role cannot read this payout.</p>
      <p v-else-if="error && !record" role="alert" class="s-card s-bad payout-ask">{{ error }}</p>
      <div v-if="record" class="s-card overflow-hidden">
        <div class="s-tile">
          <div class="payout-top">
            <p class="s-figure payout-big" :title="amount.exact">
              <span class="sr-only">Amount: </span>{{ amount.text }}{{ amount.truncated ? "…" : "" }} {{ symbol }}
            </p>
            <ProgressDots label="Progress" :steps="dots" />
          </div>
          <p v-if="toOnTop" class="payout-to">
            <span class="s-muted">To</span>
            <CopyValue v-if="row.toFull" :value="row.toFull" :shown="row.to" what="address" />
            <span v-else class="s-muted">Withheld</span>
          </p>
        </div>

        <div class="payout-line s-rule">
          <p class="payout-line-text">
            <StatusMark
              :tone="shortfall ? 'warn' : mark.tone"
              :icon="shortfall ? 'warning' : mark.icon"
              quiet=""
              class="payout-line-icon"
            />
            <span class="payout-line-words">
              <template v-if="shortfall">
                <span class="font-semibold"><span class="sr-only">Warning: </span>Waiting for funds:</span>
                <span class="s-warn s-num">{{ shortfall.text }}</span>
              </template>
              <template v-else>
                <span class="font-semibold"><span class="sr-only">Status: </span>{{ mark.word }}</span>
                <span v-if="lineDetail" class="s-muted" :title="lineTitle">{{ lineDetail }}</span>
              </template>
            </span>
          </p>
          <span v-if="awaitsApproval && mayApprove" class="flex flex-wrap gap-2">
            <ApprovePayout
              :withdrawal-id="String(record.id)"
              approve
              :amount="`${amount.exact} ${symbol}`.trim()"
              :held="heldFor"
              :held-by="paidHashes"
              :may-land="mayLandHashes"
              :destination="approvalDestination"
              @decided="load"
              @changed="load"
            />
            <ApprovePayout
              :withdrawal-id="String(record.id)"
              :approve="false"
              :amount="`${amount.exact} ${symbol}`.trim()"
              :held="heldFor"
              :held-by="paidHashes"
              :may-land="mayLandHashes"
              @decided="load"
              @changed="load"
            />
          </span>
          <RouterLink v-if="shortfall && topUpHref" :to="topUpHref" class="s-btn s-btn-primary">Top up</RouterLink>
          <p v-else-if="shortfall" class="s-muted m-0">{{ ASK_TO_TOP_UP }}</p>
          <a
            v-else-if="explorerUrl"
            :href="explorerUrl"
            target="_blank"
            rel="noopener noreferrer"
            class="s-link"
            aria-label="View transaction on the explorer"
          >
            View transaction
            <Icon name="outgoing" />
          </a>
        </div>

        <div class="s-rule">
          <h2 class="m-0 text-sm">
            <button
              type="button"
              class="s-row payout-more"
              :aria-expanded="more ? 'true' : 'false'"
              aria-controls="payout-details"
              @click="more = !more"
            >
              <span>Details</span>
              <Icon :name="more ? 'up' : 'down'" class="flex-none" style="color: #9aa7b4" />
            </button>
          </h2>
          <div v-if="more" id="payout-details" class="payout-details">
            <!-- Why it waits or failed, in full; a shortfall's line, or the earlier payout's below, already says it. -->
            <p
              v-if="details.why && !shortfall && !(mayLandHashes.length && waitingReason === 'needs_operator')"
              class="payout-why s-muted"
            >
              <DocsText :text="details.why" />
            </p>
            <dl>
              <div v-for="item in details.rows" :key="item.label">
                <dt>{{ item.label }}</dt>
                <dd :class="{ 's-muted font-normal': item.muted }">
                  <CopyValue v-if="item.copy" :value="item.copy" :shown="item.value" :what="item.what" />
                  <template v-else
                    ><ChainDot v-if="item.chain" :chain="item.chain" small /><span class="truncate">{{
                      item.value
                    }}</span></template
                  >
                </dd>
              </div>
            </dl>
            <div class="flex flex-wrap items-center gap-4">
              <RouterLink v-if="chainRecord" :to="chainRecord" class="s-link">
                On-chain record
                <Icon name="chevron" />
              </RouterLink>
              <!-- The transfer to check before any door: a row of its own, the doors after it. -->
              <p
                v-for="held in heldBy"
                :key="held.incident_id ?? held.tx_hash"
                class="m-0 flex basis-full flex-wrap items-center gap-2"
              >
                <span class="s-muted">{{
                  held.chain_transaction_id ? "Looks paid by" : "An earlier payout may still arrive:"
                }}</span>
                <CopyValue :value="held.tx_hash" :shown="shortAddress(held.tx_hash)" what="transaction hash" />
                <span class="s-muted">on {{ row.network }}</span>
                <RouterLink v-if="held.incident_id && opensItsCase" to="/cases?tab=treasury" class="s-link"
                  >Its case</RouterLink
                >
              </p>
              <p v-if="mayLandHashes.length" class="s-muted m-0 max-w-prose basis-full">
                <DocsText
                  :text="
                    earlierPayoutText(
                      record._chain_code,
                      record.status === 'queued' && !paidHashes.length,
                      nonceGap,
                      mayEnd,
                    )
                  "
                />
              </p>
              <p v-if="endNote" class="s-muted m-0 basis-full">{{ endNote }}</p>
              <PaidBy
                v-if="mayEnd && offersPaidBy"
                :withdrawal-id="String(record.id)"
                :facts="doorFacts"
                :held-by="paidHashes"
                @toggle="decide"
              />
              <FailPayout
                v-if="mayEnd && offersNotPaid"
                :withdrawal-id="String(record.id)"
                :facts="doorFacts"
                :held-by="paidHashes"
                :may-land="mayLandHashes"
                @toggle="decide"
              />
              <p v-if="nonceGap && nonceFillText(nonceGap)" class="s-muted m-0 basis-full">
                {{ nonceFillText(nonceGap) }}
              </p>
              <FillNonce v-if="stuck && nonceGap?.empty_nonce" :gap="nonceGap" @toggle="decide" />
              <ReasonDoor
                v-if="
                  record.status === 'queued' &&
                  paidHashes.length &&
                  !mayLandHashes.length &&
                  can(core.adminUser, RELEASE_PAYOUT_DOOR)
                "
                label="Send anyway"
                title="Send this payout?"
                :path="`/withdrawals/${encodeURIComponent(String(record.id))}/release`"
                :facts="doorFacts"
                :note="releaseNote"
                confirm="Send payout"
                done="Released: its lane sends it next"
                @toggle="decide"
              />
            </div>
          </div>
        </div>
      </div>
    </div>
  </main>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { useRoute } from "vue-router";
import { useCoreStore } from "@/stores/core";
import { callAdminForthApi } from "@/utils";
import Icon from "../components/Icon.vue";
import ApprovePayout from "../components/ApprovePayout.vue";
import ChainDot from "../components/ChainDot.vue";
import CopyValue from "../components/CopyValue.vue";
import DocsText from "../components/DocsText.vue";
import FailPayout from "../components/FailPayout.vue";
import FillNonce from "../components/FillNonce.vue";
import PaidBy from "../components/PaidBy.vue";
import ReasonDoor from "../components/ReasonDoor.vue";
import {
  ASK_TO_END,
  END_PAYOUT_DOOR,
  RELEASE_PAYOUT_DOOR,
  earlierPayoutText,
  nonceFillText,
  type HeldBy,
  type NonceGap,
} from "../shared/consoleDoors";
import LiveUpdates from "../components/LiveUpdates.vue";
import PageHeader from "../components/PageHeader.vue";
import ProgressDots from "../components/ProgressDots.vue";
import StatusMark from "../components/StatusMark.vue";
import { can } from "../shared/can";
import { consoleReply } from "../shared/api";
import { EXPLORER_TX_ANNOTATION, shortAddress } from "../shared/addressDisplay";
import { formatAssetAmount } from "../shared/exactDecimal";
import { APPROVE_PAYOUT_DOOR } from "../shared/payoutApproval";
import { agoText } from "../shared/homeBalances";
import { caseTabsFor } from "../lib/cases";
import { setPageTitle } from "../lib/pageTitle";
import { payoutDetails, payoutRow, referenceText } from "../lib/payoutList";
import { ASK_TO_TOP_UP, type Shortfall } from "../shared/treasuryReceive";
import { takesFeePolicy } from "../shared/withdrawalForm";
import { consoleCatalog } from "../lib/catalogData";
import { payoutDots, payoutMark } from "../shared/withdrawalState";

onMounted(() => setPageTitle("Payout"));

type Row = Record<string, unknown>;
const route = useRoute();
const core = useCoreStore();
const id = computed(() => String(route.params.id ?? route.params.primaryKey ?? ""));
const mayRead = computed(() => can(core.adminUser, "withdrawals:show"));
const canReadDestination = computed(() => can(core.adminUser, "field:withdrawals.destination_address"));
// The route enforces the key, and the backend decides whether the payout qualifies.
const mayEnd = computed(() => can(core.adminUser, END_PAYOUT_DOOR));
// Confirmed, then a reorg took its transaction or ran it again as a failure.
const undone = computed(() => record.value?.status === "confirmed" && record.value._undone === true);
// Confirmed on a transaction it did not sign, which a reorg took: only on EVM (takesFeePolicy) can the backend prove
// that one dead.
const PAYMENT_REORGED =
  "A chain reorganisation took back the transaction that paid this payout, and it may land again. The payout stays " +
  "confirmed. Look the transaction up on an explorer and tell the merchant what the chain shows.";
// Its own, on a network whose sends the backend never proves dead after a confirmation (fail_reorged_payout.go).
const OWN_REORGED =
  "A chain reorganisation took this payout's transaction off the chain, and it may land again. Look it up on an " +
  "explorer that is not your node. If no block holds it, ask whoever owns the deployment's funds.";
const noEnd = computed(() =>
  !undone.value
    ? ""
    : record.value?._payment_reorged === true && !takesFeePolicy(record.value._chain_code)
      ? PAYMENT_REORGED
      : record.value?._off_chain === true && ["bitcoin", "solana", "xrpl"].includes(String(record.value._chain_code))
        ? OWN_REORGED
        : "",
);
const offersPaidBy = computed(() => !["confirmed", "failed"].includes(String(record.value?.status)));
// A payout that waits for approval ends by Reject.
const offersNotPaid = computed(() => (undone.value ? !noEnd.value : offersPaidBy.value && !awaitsApproval.value));
// What the two ends are for, or whom to ask without their key.
const endNote = computed(() => {
  if (noEnd.value) return noEnd.value;
  if (undone.value) {
    const end = mayEnd.value ? "end it as not paid" : ASK_TO_END;
    return record.value?._payment_reorged === true
      ? `A chain reorganisation took back the transaction that paid this payout. Look on chain: if nothing else has paid it since, and nothing can, ${end}.`
      : `A chain reorganisation undid this payout. If it cannot land again, ${end}.`;
  }
  return offersPaidBy.value && (mayEnd.value || stuck.value)
    ? `Stuck? Look on chain, then ${mayEnd.value ? "say what happened" : ASK_TO_END}.`
    : "";
});
// A payout the install's approval held: the backend refuses any other, and the key again.
const mayApprove = computed(() => can(core.adminUser, APPROVE_PAYOUT_DOOR));
const awaitsApproval = computed(() => record.value?.status === "needs_approval");
const heldFor = computed(() => (typeof record.value?.approval_reason === "string" ? record.value.approval_reason : ""));
// What Approve's code dialog names as the destination: the whole address, with an XRPL tag, as the viewer may read them.
const approvalDestination = computed(() => {
  const address = canReadDestination.value ? String(record.value?.destination_address ?? "") : "";
  const tag = record.value?.destination_tag;
  const tagged =
    record.value?._chain_code === "xrpl" &&
    can(core.adminUser, "field:withdrawals.destination_tag") &&
    tag !== null &&
    tag !== undefined &&
    tag !== "";
  return address && tagged ? `${address} (tag ${String(tag)})` : address;
});
const record = ref<Row | null>(null);
const loading = ref(false);
const error = ref("");
const more = ref(false);
const now = ref(Date.now());
// What this payout's asset queue is short (the shortfall route), and whether the viewer may top up.
const short = ref<Shortfall | null>(null);
const canTopUp = ref(false);
const coinId = ref("");
// Why a queued payout waits, as the backend reads it (the same route); null while unread or nothing holds it.
const waitingReason = ref<string | null>(null);
// What holds this payout, as every door reads it: the transfers that paid exactly it, and what may still arrive.
const heldBy = ref<HeldBy[]>([]);
const hashesOf = (rows: HeldBy[]) => [...new Set(rows.map((held) => held.tx_hash))];
const paidHashes = computed(() => hashesOf(heldBy.value.filter((held) => held.chain_transaction_id)));
const mayLandHashes = computed(() => hashesOf(heldBy.value.filter((held) => !held.chain_transaction_id)));
const opensItsCase = computed(() => caseTabsFor(core.adminUser).some((tab) => tab.id === "treasury"));
// The nonce that holds an EVM payout, for a viewer who may fill it.
const nonceGap = ref<NonceGap | null>(null);
// A case or a set-aside item of it waits for a person, whatever its status.
const needsOperator = ref(false);
// The backend's own bound (ops.PayoutOverdueAfter).
const OVERDUE_MS = 60 * 60 * 1000;
const stuck = computed(
  () =>
    undone.value ||
    (offersPaidBy.value &&
      (needsOperator.value ||
        heldBy.value.length > 0 ||
        waitingReason.value === "needs_operator" ||
        record.value?.last_error === "settlement_refused" ||
        (!awaitsApproval.value && now.value - Date.parse(String(record.value?.created_at)) >= OVERDUE_MS))),
);
// Waiting for an operator has other causes too, so the note says which payout this is for.
const releaseNote = computed(
  () =>
    "Only for a payout a transfer made outside Fiatless seemed to pay: send it once you checked on chain that " +
    "the transfer paid something else; if it paid this payout, " +
    `${mayEnd.value ? "press “This transaction paid it” instead" : ASK_TO_END}. ` +
    "If another payout has the same amount and address, ask the merchant which hash it has for each. " +
    "A wrong send pays twice.",
);
const doorFacts = computed(() => [
  { k: "Payout", v: String(record.value?.id ?? "") },
  { k: "Amount", v: `${amount.value.exact} ${symbol.value}`.trim() },
  ...(row.value.toFull ? [{ k: "To", v: row.value.toFull }] : []),
]);

const amount = computed(() => formatAssetAmount(record.value?.amount));
const symbol = computed(() => (typeof record.value?._asset_symbol === "string" ? record.value._asset_symbol : ""));
const row = computed(() =>
  payoutRow(record.value ?? {}, { canReadDestination: canReadDestination.value, now: now.value }),
);
const explained = computed(() => ({
  ...(record.value ?? {}),
  _waiting_reason: waitingReason.value,
  _needs_operator: needsOperator.value,
}));
const mark = computed(() => payoutMark(explained.value));
const dots = computed(() => payoutDots(record.value ?? {}));
const toOnTop = computed(() => typeof record.value?.tx_hash === "string" && record.value.tx_hash !== "");
const explorerUrl = computed(() =>
  typeof record.value?.[EXPLORER_TX_ANNOTATION] === "string" ? String(record.value[EXPLORER_TX_ANNOTATION]) : "",
);
const holding = (value: string, unit: string) => {
  const shown = formatAssetAmount(value);
  return `${shown.text}${shown.truncated ? "…" : ""} ${unit}`.trim();
};
const shortfall = computed(() =>
  record.value?.status === "queued" && short.value
    ? {
        text: `${holding(short.value.shortfall, short.value.symbol)} short${short.value.queued_count > 1 ? " plus fees" : ""}`,
      }
    : null,
);
const topUpHref = computed(() => {
  if (!canTopUp.value || !short.value) return "";
  return `/receive?${coinId.value ? `coin=${encodeURIComponent(coinId.value)}&` : ""}network=${encodeURIComponent(short.value.network_id)}`;
});
// Confirmed says when; any other state its one-line reason.
const completed = computed(() => (typeof record.value?.completed_at === "string" ? record.value.completed_at : null));
const lineDetail = computed(() =>
  record.value?.status === "confirmed" && mark.value.tone === "good"
    ? agoText(completed.value, now.value)
    : mark.value.reason,
);
const lineTitle = computed(() => (record.value?.status === "confirmed" ? row.value.at : undefined));
const details = computed(() =>
  payoutDetails(explained.value, {
    canReadDestination: canReadDestination.value,
    canReadTag: can(core.adminUser, "field:withdrawals.destination_tag"),
    now: now.value,
    inTreasury: shortfall.value && short.value ? holding(short.value.payable, short.value.symbol) : null,
  }),
);
const chainRecord = computed(() =>
  typeof record.value?.chain_transaction_id === "string" && can(core.adminUser, "chain_transactions:show")
    ? `/resource/chain_transactions/show/${encodeURIComponent(record.value.chain_transaction_id)}`
    : "",
);

// A queued payout's shortfall, the transfers that seem to have paid a payout that has not ended, and the coin Top up
// preselects; a failed read leaves the plain status line.
async function readShortfall(payout: Row) {
  let body: any = null;
  if (payout.status !== "failed" && (payout.status !== "confirmed" || payout._undone === true)) {
    try {
      const reply = await consoleReply("GET", `/withdrawals/${encodeURIComponent(String(payout.id))}/shortfall`);
      body = reply.ok ? reply.body : null;
    } catch {
      // Unread: the plain status line.
    }
  }
  if (deciding) return;
  short.value = Array.isArray(body?.shortfalls) ? (body.shortfalls[0] ?? null) : null;
  canTopUp.value = body?.can_top_up === true;
  waitingReason.value = typeof body?.waiting_reason === "string" ? body.waiting_reason : null;
  needsOperator.value = body?.needs_operator === true;
  heldBy.value = Array.isArray(body?.held_by) ? body.held_by : [];
  nonceGap.value = body?.nonce_gap ?? null;
  if (short.value && canTopUp.value && !coinId.value && can(core.adminUser, "custom:reference.read")) {
    try {
      const { assets } = await consoleCatalog(core.adminUser);
      coinId.value = String(assets.find((asset) => asset.id === payout.chain_asset_id)?.coin_id ?? "");
    } catch {
      // Top up then opens Receive on the network's own coin.
    }
  }
}

// An open dialog belongs to a button the new state may drop, with the result: the page reads it once the dialog closes.
let deciding = false;
function decide(open: boolean) {
  deciding = open;
  if (!open) void load();
}

let opened = false;
let again = false;
async function load() {
  if (!mayRead.value || deciding) return;
  // A change during a read may have missed it: read once more after.
  if (loading.value) {
    again = true;
    return;
  }
  loading.value = true;
  try {
    const result = await callAdminForthApi({
      path: "/get_resource_data",
      method: "POST",
      body: {
        resourceId: "withdrawals",
        source: "show",
        limit: 1,
        offset: 0,
        filters: [{ field: "id", operator: "eq", value: id.value }],
        sort: [],
      },
    });
    if (!result || result.error || !Array.isArray(result.data) || !result.data[0])
      throw new Error(result?.error || "This payout could not be found.");
    if (deciding) return;
    now.value = Date.now();
    record.value = result.data[0];
    error.value = "";
    await readShortfall(result.data[0]);
    // What a stuck payout waits for, and its doors, are in Details: they open once, and stay as the viewer leaves them.
    if (!opened && stuck.value) {
      opened = true;
      more.value = true;
    }
  } catch (failure) {
    // A failed re-read keeps the last one on screen.
    if (!record.value) error.value = failure instanceof Error ? failure.message : "Could not read this payout.";
  } finally {
    loading.value = false;
  }
  if (again) {
    again = false;
    await load();
  }
}

onMounted(load);
</script>
