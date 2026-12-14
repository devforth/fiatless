<template>
  <main class="console-page">
    <div class="console-stack">
      <p v-if="!mayCreate" class="s-card s-muted payout-ask">Ask an admin to send payouts</p>
      <PayoutKeyLine v-else-if="keyCannot" class="s-card payout-ask" />
      <template v-else-if="keyChecked">
        <LiveUpdates v-if="step === 'form'" :topics="['balances']" @change="readAvailable(true)" />

        <section v-if="step === 'form'" aria-labelledby="payout-form" class="s-card overflow-hidden">
          <h2 id="payout-form" ref="heading" tabindex="-1" class="sr-only">Payout</h2>
          <div class="payout-form">
            <p v-if="catalogError" role="alert" class="s-bad m-0">{{ catalogError }}</p>
            <div class="payout-pick">
              <p class="s-label">Network</p>
              <Segmented
                label="Network"
                class="payout-nets"
                :model-value="networkId ?? ''"
                @update:model-value="chooseNetwork"
                :options="networks.map((entry) => ({ id: entry.id, label: entry.title, chain: entry.chain }))"
              />
            </div>
            <div v-if="network" class="payout-pick">
              <p class="s-label">Asset</p>
              <Segmented
                label="Asset"
                :model-value="assetId ?? ''"
                @update:model-value="chooseAsset"
                :options="network.assets.map((entry) => ({ id: entry.value, label: entry.symbol }))"
              />
            </div>

            <div class="payout-split">
              <div class="payout-fields">
                <div>
                  <label for="payout-amount"
                    >Amount<span v-if="asset" class="sr-only"> in {{ asset.symbol }}</span></label
                  >
                  <div class="relative">
                    <input
                      id="payout-amount"
                      v-model="amount"
                      class="s-field payout-amount"
                      type="text"
                      inputmode="decimal"
                      autocomplete="off"
                      placeholder="0.00"
                      aria-required="true"
                      :aria-invalid="problems.amount ? 'true' : 'false'"
                      :aria-describedby="problems.amount ? 'payout-amount-e' : undefined"
                    />
                    <span v-if="asset" aria-hidden="true" class="payout-unit">{{ asset.symbol }}</span>
                    <button
                      v-if="maxAmount"
                      type="button"
                      class="payout-max"
                      :aria-label="`Max: use all ${availableText}`"
                      @click="amount = maxAmount"
                    >
                      Max
                    </button>
                  </div>
                  <p v-if="problems.amount" id="payout-amount-e" class="payout-error">
                    <svg
                      width="16"
                      height="16"
                      viewBox="0 0 24 24"
                      fill="none"
                      stroke="currentColor"
                      stroke-width="2"
                      stroke-linecap="round"
                      stroke-linejoin="round"
                      aria-hidden="true"
                      class="flex-none"
                    >
                      <path d="M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM9 9l6 6M15 9l-6 6" />
                    </svg>
                    <span><span class="sr-only">Error: </span>{{ problems.amount }}</span>
                  </p>
                </div>

                <div>
                  <label for="payout-to">Destination</label>
                  <input
                    id="payout-to"
                    v-model="address"
                    class="s-field"
                    type="text"
                    autocomplete="off"
                    spellcheck="false"
                    aria-required="true"
                    :aria-invalid="problems.to ? 'true' : 'false'"
                    :aria-describedby="problems.to || ownerHint ? 'payout-to-e' : undefined"
                  />
                  <p v-if="problems.to" id="payout-to-e" class="payout-error">
                    <svg
                      width="16"
                      height="16"
                      viewBox="0 0 24 24"
                      fill="none"
                      stroke="currentColor"
                      stroke-width="2"
                      stroke-linecap="round"
                      stroke-linejoin="round"
                      aria-hidden="true"
                      class="flex-none"
                    >
                      <path d="M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM9 9l6 6M15 9l-6 6" />
                    </svg>
                    <span><span class="sr-only">Error: </span>{{ problems.to }}</span>
                  </p>
                  <p v-else-if="ownerHint" id="payout-to-e" class="payout-hint">{{ ownerHint }}</p>
                </div>

                <div v-if="asset?.usesTag">
                  <label for="payout-tag">Tag</label>
                  <input
                    id="payout-tag"
                    v-model="tag"
                    class="s-field"
                    type="text"
                    inputmode="numeric"
                    autocomplete="off"
                    placeholder="Optional"
                    :aria-invalid="problems.tag ? 'true' : 'false'"
                    :aria-describedby="problems.tag ? 'payout-tag-e' : undefined"
                  />
                  <p v-if="problems.tag" id="payout-tag-e" class="payout-error">
                    <svg
                      width="16"
                      height="16"
                      viewBox="0 0 24 24"
                      fill="none"
                      stroke="currentColor"
                      stroke-width="2"
                      stroke-linecap="round"
                      stroke-linejoin="round"
                      aria-hidden="true"
                      class="flex-none"
                    >
                      <path d="M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM9 9l6 6M15 9l-6 6" />
                    </svg>
                    <span><span class="sr-only">Error: </span>{{ problems.tag }}</span>
                  </p>
                </div>

                <!-- The audit reason: kept in the audit log, never sent to the recipient. -->
                <div>
                  <label for="payout-reason">Reason</label>
                  <input
                    id="payout-reason"
                    v-model="reason"
                    class="s-field"
                    type="text"
                    autocomplete="off"
                    aria-required="true"
                  />
                </div>

                <!-- Only an EVM network's payouts take a speed; every other network pays its one fee. -->
                <div v-if="asset?.takesFeePolicy" class="payout-pick">
                  <p class="s-label">Fee</p>
                  <Segmented
                    label="Fee"
                    :model-value="feePolicy"
                    @update:model-value="chooseFee"
                    :options="FEE_POLICIES.map((policy) => ({ id: policy, label: feeLabel(policy) }))"
                  />
                </div>
                <p v-if="fee" class="s-muted payout-hint">{{ fee }}</p>
                <p v-if="blocked" class="s-warn payout-hint">{{ blocked }}</p>
              </div>

              <div v-if="asset && mayReadBalance" class="payout-available">
                <p class="s-label">Available</p>
                <p class="s-figure" :title="available ?? undefined">{{ availableText || "…" }}</p>
                <p v-if="availableUsd" class="s-helper s-num">{{ availableUsd }}</p>
                <p v-if="notSpendable" class="s-warn payout-hint">{{ notSpendable }}</p>
                <dl v-if="left" aria-live="polite" class="payout-left">
                  <div>
                    <dt :class="left.short ? 's-warn' : 's-muted'">
                      <svg
                        v-if="left.short"
                        width="16"
                        height="16"
                        viewBox="0 0 24 24"
                        fill="none"
                        stroke="currentColor"
                        stroke-width="2"
                        stroke-linecap="round"
                        stroke-linejoin="round"
                        aria-hidden="true"
                        class="flex-none"
                      >
                        <path d="M12 3.8 2.8 19.5h18.4zM12 9.8v4.6M12 17v.2" />
                      </svg>
                      <span>{{ left.short ? "Short" : "Left" }}</span>
                    </dt>
                    <dd :class="{ 's-warn': left.short }">{{ holding(left.value) }}</dd>
                  </div>
                </dl>
              </div>
            </div>
          </div>
          <div class="payout-actions s-rule">
            <RouterLink to="/resource/withdrawals" class="s-btn">Cancel</RouterLink>
            <button type="button" class="s-btn" :class="{ 's-btn-primary': ready }" :disabled="!ready" @click="review">
              Review
            </button>
          </div>
        </section>

        <section
          v-else-if="step === 'review' && submission && asset && network"
          aria-labelledby="payout-review"
          class="s-card overflow-hidden"
        >
          <div class="s-tile">
            <h2 id="payout-review" ref="heading" tabindex="-1" class="s-label">Review</h2>
            <p class="s-figure payout-big">
              <span class="sr-only">Amount: </span>{{ submission.amount }} {{ asset.symbol }}
            </p>
          </div>
          <dl class="payout-rows">
            <div>
              <dt>To</dt>
              <dd>{{ submission.destination.address }}</dd>
            </div>
            <div>
              <dt>Network</dt>
              <dd>
                <ChainDot :chain="network.chain" small /><span class="min-w-0">{{ network.title }}</span>
              </dd>
            </div>
            <div v-if="asset.usesTag">
              <dt>Tag</dt>
              <dd>{{ submission.destination.tag ?? "None" }}</dd>
            </div>
            <div v-if="submission.fee_policy">
              <dt>Fee</dt>
              <dd>{{ feeLabel(submission.fee_policy) }}</dd>
            </div>
            <div>
              <dt>Reason</dt>
              <dd>{{ submission.reason }}</dd>
            </div>
          </dl>
          <ul role="list" class="payout-warnings s-rule">
            <li v-for="warning in warnings" :key="warning" class="s-warn">
              <svg
                width="16"
                height="16"
                viewBox="0 0 24 24"
                fill="none"
                stroke="currentColor"
                stroke-width="2"
                stroke-linecap="round"
                stroke-linejoin="round"
                aria-hidden="true"
              >
                <path d="M12 3.8 2.8 19.5h18.4zM12 9.8v4.6M12 17v.2" />
              </svg>
              <span><span class="sr-only">Warning: </span>{{ warning }}</span>
            </li>
          </ul>
          <p v-if="failure" role="alert" class="payout-failure s-bad">{{ failure }}</p>
          <div class="payout-actions s-rule">
            <button type="button" class="s-btn" :disabled="sending" @click="back">Back</button>
            <button type="button" class="s-btn s-btn-primary" :disabled="sending" @click="send">Send payout</button>
          </div>
        </section>

        <section
          v-else-if="step === 'done' && submission && asset"
          aria-labelledby="payout-done"
          class="s-card overflow-hidden"
        >
          <div class="s-tile">
            <div class="payout-top">
              <p class="s-figure payout-big">
                <span class="sr-only">Amount: </span>{{ submission.amount }} {{ asset.symbol }}
              </p>
              <ProgressDots label="Progress" :steps="payoutDots({ status: result?.status })" />
            </div>
          </div>
          <div class="payout-line s-rule">
            <div class="payout-line-text">
              <svg
                width="20"
                height="20"
                viewBox="0 0 24 24"
                fill="none"
                stroke="#5DD6A0"
                stroke-width="2"
                stroke-linecap="round"
                stroke-linejoin="round"
                aria-hidden="true"
                class="flex-none"
              >
                <path d="M5 12.5l4.5 4.5L19 7.5" />
              </svg>
              <div class="payout-line-words">
                <h2 id="payout-done" ref="heading" tabindex="-1" class="payout-line-word">
                  {{ result?.status === "queued" ? "Payout queued" : "Payout created" }}
                </h2>
                <span class="s-muted">{{ referenceText(`console:${submission.submission_id}`) }}</span>
              </div>
            </div>
            <RouterLink to="/resource/withdrawals" class="s-btn s-btn-primary">Done</RouterLink>
          </div>
        </section>

        <section v-else-if="step === 'unknown'" aria-labelledby="payout-unknown" class="s-card">
          <div class="payout-line">
            <div class="payout-line-text">
              <svg
                width="20"
                height="20"
                viewBox="0 0 24 24"
                fill="none"
                stroke="#F2B45C"
                stroke-width="2"
                stroke-linecap="round"
                stroke-linejoin="round"
                aria-hidden="true"
                class="flex-none"
              >
                <path d="M12 3.8 2.8 19.5h18.4zM12 9.8v4.6M12 17v.2" />
              </svg>
              <div class="min-w-0">
                <h2 id="payout-unknown" ref="heading" tabindex="-1" class="payout-line-word">
                  <span class="sr-only">Warning: </span>Result unknown
                </h2>
                <p class="s-muted m-0">A retry cannot send twice.</p>
              </div>
            </div>
            <RouterLink to="/resource/withdrawals" class="s-btn">Close</RouterLink>
            <button type="button" class="s-btn s-btn-primary" :disabled="sending" @click="send">Retry</button>
          </div>
        </section>

        <p class="sr-only" role="status">{{ live }}</p>
      </template>
    </div>
  </main>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useCoreStore } from "@/stores/core";
import ChainDot from "../components/ChainDot.vue";
import LiveUpdates from "../components/LiveUpdates.vue";
import ProgressDots from "../components/ProgressDots.vue";
import PayoutKeyLine from "../components/PayoutKeyLine.vue";
import Segmented from "../components/Segmented.vue";
import { can } from "../shared/can";
import { canonicalExactDecimal, formatAssetAmount, isPositiveExactDecimal } from "../shared/exactDecimal";
import { referenceText, usdOf } from "../lib/payoutList";
import type { Rate } from "../shared/rates";
import { payableOf } from "../shared/treasuryCount";
import {
  FEE_POLICIES,
  feeLine,
  formProblems,
  leftAfter,
  mintSubmissionId,
  notSpendableReason,
  payoutNetworks,
  reviewWarnings,
  sendPayout,
  treasuryBlock,
  validateTag,
  type AssetOption,
  type FeePolicy,
  type OwnAddress,
  type PayoutFee,
  type WithdrawalSubmission,
} from "../shared/withdrawalForm";
import { payoutDots } from "../shared/withdrawalState";
import { consoleGet, consoleReply } from "../shared/api";
import { keyCreatesPayouts } from "../shared/payoutKey";

const core = useCoreStore();
// The route and the backend enforce the same keys; these only decide rendering.
const mayCreate = computed(() => can(core.adminUser, "custom:withdrawals.create"));
const mayReadBalance = computed(() => can(core.adminUser, "custom:balances.read"));
// The backend's word on this console's own key: no form it would refuse (GET /withdrawals/access, or a create's 403).
const keyChecked = ref(false);
const keyCannot = ref(false);

type Step = "form" | "review" | "done" | "unknown";
const step = ref<Step>("form");
const heading = ref<HTMLElement | null>(null);

const catalog = ref<AssetOption[]>([]);
const catalogError = ref("");
const networks = computed(() => payoutNetworks(catalog.value));
const networkId = ref<string | null>(null);
const assetId = ref<string | null>(null);
const network = computed(() => networks.value.find((entry) => entry.id === networkId.value) ?? null);
const asset = computed(() => network.value?.assets.find((entry) => entry.value === assetId.value) ?? null);

const amount = ref("");
const address = ref("");
const tag = ref("");
const reason = ref("");
const feePolicy = ref<FeePolicy>("normal");
const feeLabel = (policy: string) => `${policy.charAt(0).toUpperCase()}${policy.slice(1)}`;

const problems = computed(() =>
  formProblems({
    amount: amount.value,
    decimals: asset.value?.decimals ?? null,
    address: address.value,
    tag: tag.value,
    tagged: Boolean(asset.value?.usesTag),
  }),
);
const ownerHint = computed(() =>
  asset.value?.destinationType === "wallet_owner" ? "Wallet address, not token account" : "",
);

// The fee line and the treasury's verdict for what the form holds, read a moment after it changes; a late answer about
// an earlier amount is dropped.
const estimate = ref<PayoutFee | null>(null);
let estimateTimer: ReturnType<typeof setTimeout> | undefined;
let estimateRead = 0;
function readEstimate() {
  clearTimeout(estimateTimer);
  estimate.value = null;
  const read = ++estimateRead;
  const option = asset.value;
  const to = address.value.trim();
  const sum = amount.value.trim();
  if (!option || sum === "" || to === "" || problems.value.amount || problems.value.to) return;
  estimateTimer = setTimeout(async () => {
    const query = new URLSearchParams({ asset_id: option.value, address: to, amount: sum });
    if (option.takesFeePolicy) query.set("fee_policy", feePolicy.value);
    try {
      const reply = await consoleReply("GET", `/withdrawals/fee-estimate?${query}`);
      if (read === estimateRead) estimate.value = reply.ok ? (reply.body as PayoutFee) : null;
    } catch {
      // No line and no verdict: the backend still decides when the payout is sent.
    }
  }, 400);
}
watch([assetId, amount, address, feePolicy], readEstimate);
onBeforeUnmount(() => clearTimeout(estimateTimer));
const fee = computed(() => feeLine(estimate.value));
const blocked = computed(() =>
  treasuryBlock(estimate.value, amount.value.trim(), asset.value?.symbol ?? "", asset.value?.standard === "native"),
);

const ready = computed(
  () =>
    Boolean(asset.value) &&
    amount.value.trim() !== "" &&
    address.value.trim() !== "" &&
    reason.value.trim() !== "" &&
    !problems.value.amount &&
    !problems.value.to &&
    !problems.value.tag &&
    !blocked.value,
);

// Available: the payout gates' own figure (fees and what the treasury keeps already off), and why a balance is held.
const available = ref<string | null>(null);
const notSpendable = ref("");
const rates = ref<Rate[]>([]);
const holding = (value: string) => {
  const shown = formatAssetAmount(value);
  return `${shown.text}${shown.truncated ? "…" : ""} ${asset.value?.symbol ?? ""}`.trim();
};
const availableText = computed(() => (available.value === null ? "" : holding(available.value)));
const availableUsd = computed(() => usdOf(available.value, asset.value?.coinCode ?? "", rates.value, Date.now()));
const maxAmount = computed(() =>
  available.value !== null && isPositiveExactDecimal(available.value) ? canonicalExactDecimal(available.value) : "",
);
const left = computed(() =>
  problems.value.amount || amount.value.trim() === "" ? null : leftAfter(available.value, amount.value.trim()),
);

type LedgerRow = { asset_id: string; confirmed: string; held: string; available: string; spendable: boolean };
let balanceRead: AbortController | undefined;
let again = false;

// quiet = a live re-read: it keeps the shown figure, also on failure, and runs once after a read in flight.
async function readAvailable(quiet = false) {
  if (quiet && balanceRead) {
    again = true;
    return;
  }
  balanceRead?.abort();
  balanceRead = undefined;
  again = false;
  if (!quiet) {
    available.value = null;
    notSpendable.value = "";
  }
  const option = asset.value;
  if (!option || !mayReadBalance.value) return;
  const id = option.value;
  const controller = (balanceRead = new AbortController());
  try {
    const options = { signal: controller.signal };
    const [chainBody, ledgerBody, custodyBody] = await Promise.all([
      consoleGet<any>("/overview/treasury", options),
      consoleGet<any>(`/overview/ledger?network_id=${encodeURIComponent(option.networkId)}`, options),
      consoleGet<any>("/treasury", options),
    ]);
    if (controller.signal.aborted) return;
    const ledger = (ledgerBody.balances ?? []).find((row: LedgerRow) => row.asset_id === id);
    const reserves = Array.isArray(chainBody.reserves) ? chainBody.reserves : null;
    available.value = payableOf(custodyBody.networks, id);
    notSpendable.value = notSpendableReason(ledger, option, reserves);
  } catch {
    // Unknown stays unknown: no figure, no Left, no Max; the payout itself is still taken.
  } finally {
    if (balanceRead === controller) {
      balanceRead = undefined;
      if (again) void readAvailable(true);
    }
  }
}

watch(assetId, () => void readAvailable());

// Another network takes another address, so the amount, the address and the tag start again.
function chooseNetwork(id: string) {
  networkId.value = id;
  assetId.value = networks.value.find((entry) => entry.id === id)?.assets[0]?.value ?? null;
  amount.value = "";
  address.value = "";
  tag.value = "";
}
function chooseAsset(id: string) {
  assetId.value = id;
  amount.value = "";
}
function chooseFee(policy: string) {
  if ((FEE_POLICIES as readonly string[]).includes(policy)) feePolicy.value = policy as FeePolicy;
}

// The submission is frozen at review: Send and Retry post this one body under its one id. Back drops it, since a
// changed body under the old key is a 409.
const submission = ref<WithdrawalSubmission | null>(null);
const own = ref<OwnAddress | null>(null);
const sending = ref(false);
const failure = ref("");
const result = ref<{ id: string; status: string } | null>(null);
const warnings = computed(() => {
  const short = left.value?.short ? formatAssetAmount(left.value.value).text : null;
  return reviewWarnings({
    own: own.value,
    tagged: Boolean(asset.value?.usesTag),
    tag: tag.value.trim(),
    short,
    symbol: asset.value?.symbol ?? "",
  });
});

async function checkDestination(id: string, to: string, forSubmission: string) {
  own.value = null;
  try {
    const reply = await consoleReply(
      "GET",
      `/withdrawals/destination-check?network_id=${encodeURIComponent(id)}&address=${encodeURIComponent(to)}`,
    );
    const answer = reply.ok ? (reply.body as OwnAddress) : null;
    // A late answer about an earlier review's network or address says nothing about this one.
    if (submission.value?.submission_id === forSubmission) own.value = answer;
  } catch {
    // No warning when the check is unavailable; the review still shows the address.
  }
}

async function show(next: Step) {
  step.value = next;
  await nextTick();
  heading.value?.focus();
}

function review() {
  const option = asset.value;
  const checkedTag = validateTag(tag.value.trim());
  if (!ready.value || !option || !checkedTag.ok) return;
  submission.value = {
    submission_id: mintSubmissionId(),
    asset_id: option.value,
    amount: amount.value.trim(),
    destination: { address: address.value.trim(), tag: checkedTag.value },
    fee_policy: option.takesFeePolicy ? feePolicy.value : null,
    reason: reason.value.trim(),
  };
  failure.value = "";
  void checkDestination(option.networkId, address.value.trim(), submission.value.submission_id);
  void show("review");
}

function back() {
  if (sending.value) return;
  submission.value = null;
  failure.value = "";
  void show("form");
}

async function send() {
  if (!submission.value || sending.value) return;
  sending.value = true;
  failure.value = "";
  const outcome = await sendPayout(submission.value);
  sending.value = false;
  if (outcome.kind === "done") {
    result.value = { id: outcome.id, status: outcome.status };
    void show("done");
  } else if (outcome.kind === "unknown") {
    void show("unknown");
  } else if (outcome.kind === "key") {
    keyCannot.value = true;
  } else {
    // Refused: nothing was queued; the operator reads the backend's words and may go back.
    failure.value = outcome.message;
    if (step.value !== "review") void show("review");
  }
}

const live = computed(() => {
  if (step.value === "form") {
    const wrong = problems.value.amount || problems.value.to || problems.value.tag;
    return wrong ? `Error: ${wrong}` : blocked.value ? `Warning: ${blocked.value}` : "";
  }
  return { review: "Review the payout.", done: "Payout queued.", unknown: "The result is unknown." }[step.value];
});

onMounted(async () => {
  if (!mayCreate.value) return;
  const access = await consoleReply("GET", "/withdrawals/access").catch(() => null);
  keyCannot.value = !keyCreatesPayouts(access?.ok ?? false, access?.body ?? null);
  keyChecked.value = true;
  if (keyCannot.value) return;
  try {
    const body = await consoleGet<{ assets?: unknown } | null>("/withdrawals/options");
    if (!Array.isArray(body?.assets)) throw new Error("The backend listed no assets.");
    catalog.value = body.assets;
    // One network: nothing to choose.
    if (networks.value.length === 1) chooseNetwork(networks.value[0].id);
  } catch (error: unknown) {
    catalogError.value = `Could not load assets: ${error instanceof Error ? error.message : String(error)}`;
  }
  if (can(core.adminUser, "custom:reference.read")) {
    try {
      const reply = await consoleReply("GET", "/rates");
      const data = (reply.body as { data?: unknown } | null)?.data;
      rates.value = reply.ok && Array.isArray(data) ? data : [];
    } catch {
      // No price, no dollars line.
    }
  }
});
</script>
