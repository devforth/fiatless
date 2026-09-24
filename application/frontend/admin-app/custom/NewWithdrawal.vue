<template>
  <template v-if="mayCreate">
    <Button @click="openDialog" icon="flowbite:plus-solid">New payout</Button>
    <Teleport to="body">
    <dialog
      ref="dialog"
      class="payout-dialog border border-consoleLineStrong bg-consolePage text-consoleText"
      aria-labelledby="payout-title"
      @cancel="sending && $event.preventDefault()"
      @close="open = false"
    >
      <LiveUpdates v-if="open" :topics="['balances']" @change="readAvailable(true)" />
      <header class="flex items-center justify-between gap-4 border-b border-consoleLine px-5 py-4">
        <h2 id="payout-title" class="text-xl font-semibold">New payout</h2>
        <button class="payout-close text-consoleTextDim" type="button" aria-label="Close" :disabled="sending" @click="closeDialog">
          <svg viewBox="0 0 16 16" width="16" height="16" fill="none" stroke="currentColor" stroke-width="1.5" aria-hidden="true"><path d="m4 4 8 8M12 4l-8 8" /></svg>
        </button>
      </header>

      <div class="payout-body">
        <template v-if="step === 'form'">
          <p v-if="catalogError" role="alert" class="mb-3 text-sm text-consoleNegative">{{ catalogError }}</p>
          <p v-else-if="!catalogLoaded" role="status" class="mb-3 text-sm text-consoleTextDim">Loading assets…</p>
          <p v-else-if="!catalog.length" role="status" class="mb-3 text-sm text-consoleTextDim">No assets can be paid out.</p>
          <form class="payout-fields" @submit.prevent="review">
            <div>
              <label for="payout-asset">Asset</label>
              <select id="payout-asset" ref="assetInput" v-model="assetId" autofocus required :disabled="!catalogLoaded">
                <option :value="null" disabled>Select an asset</option>
                <option v-for="option in catalog" :key="option.value" :value="option.value">{{ option.label }}</option>
              </select>
            </div>
            <div>
              <label for="payout-amount">Amount</label>
              <div class="relative">
                <input id="payout-amount" v-model="amount" type="text" inputmode="decimal" required placeholder="0.00" autocomplete="off" :aria-invalid="amountInvalid" aria-describedby="payout-amount-help" class="text-right font-mono" :style="{ paddingRight: asset ? '5.5rem' : undefined }" />
                <span v-if="asset" class="absolute right-3 top-2 font-mono text-consoleTextDim">{{ asset.symbol }}</span>
              </div>
              <p id="payout-amount-help" class="payout-help" :class="amountInvalid ? 'text-consoleNegative' : 'text-consoleTextDim'" :title="amountInvalid ? undefined : availableExact">{{ amountInvalid && !amountCheck.ok ? amountCheck.error : availableText }}</p>
              <p v-if="balanceState === 'ready' && notSpendable" class="payout-help text-consoleWarning">{{ notSpendable }}</p>
            </div>
            <div class="payout-wide">
              <label for="payout-address">Destination</label>
              <input id="payout-address" v-model="address" type="text" required autocomplete="off" spellcheck="false" :aria-invalid="addressInvalid" aria-describedby="payout-address-help" class="font-mono" />
              <p id="payout-address-help" class="payout-help" :class="addressInvalid ? 'text-consoleNegative' : 'text-consoleTextDim'">{{ addressInvalid && !addressCheck.ok ? addressCheck.error : asset?.destinationType === 'wallet_owner' ? 'Wallet owner address, not a token account.' : '' }}</p>
            </div>
            <div v-if="asset?.usesTag">
              <label for="payout-tag">Tag</label>
              <input id="payout-tag" v-model="tag" type="text" inputmode="numeric" placeholder="Optional" :aria-invalid="tagInvalid" aria-describedby="payout-tag-help" class="font-mono" />
              <p id="payout-tag-help" class="payout-help" :class="tagInvalid ? 'text-consoleNegative' : 'text-consoleTextDim'">{{ tagInvalid && !tagCheck.ok ? tagCheck.error : 'Required by some recipients.' }}</p>
            </div>
            <div>
              <label for="payout-fee">Fee</label>
              <select id="payout-fee" v-model="feePolicy">
                <option v-for="policy in FEE_POLICIES" :key="policy" :value="policy">{{ policy.charAt(0).toUpperCase() + policy.slice(1) }}</option>
              </select>
            </div>
            <div class="payout-wide">
              <label for="payout-reason">Reason</label>
              <textarea id="payout-reason" v-model="reason" rows="2" placeholder="Audit only; not sent to the recipient." required />
            </div>
          </form>
        </template>

        <section v-else-if="step === 'confirm'" aria-labelledby="payout-review-title">
          <h3 id="payout-review-title" ref="reviewTitle" tabindex="-1" class="font-mono text-2xl font-semibold tabular-nums">{{ amount.trim() }} <span class="text-base font-normal text-consoleTextDim">{{ asset?.symbol }}</span></h3>
          <p class="mt-1 text-sm text-consoleTextDim">{{ asset?.network }}</p>
          <dl class="payout-review">
            <div><dt>Destination</dt><dd class="break-all font-mono">{{ address.trim() }}</dd></div>
            <div v-if="asset?.usesTag"><dt>Tag</dt><dd class="font-mono">{{ tag.trim() || 'No tag — confirm the recipient needs none.' }}</dd></div>
            <div><dt>Fee</dt><dd class="capitalize">{{ feePolicy }}</dd></div>
            <div><dt>Reason</dt><dd class="whitespace-pre-wrap">{{ reason.trim() }}</dd></div>
          </dl>
          <p v-if="ownWarning" role="alert" class="payout-warning mt-5 text-sm font-semibold">{{ ownWarning }}</p>
          <p class="payout-warning mt-5 text-sm font-semibold">A sent payout cannot be recalled.</p>
          <p v-if="failure" role="alert" class="mt-4 text-sm text-consoleNegative">{{ failure }}</p>
        </section>

        <section v-else-if="step === 'done'" role="status">
          <h3 class="text-lg font-semibold">Payout {{ result?.status === 'queued' ? 'queued' : 'created' }}</h3>
          <a v-if="result?.id" :href="`${CONSOLE_BASE_URL}/resource/withdrawals/show/${result.id}`" class="mt-3 inline-block text-sm text-consoleLink hover:underline">Open payout</a>
        </section>
        <section v-else role="alert">
          <h3 class="text-lg font-semibold text-consoleWarning">The result is not confirmed</h3>
          <p class="mt-3 text-sm text-consoleNegative">{{ failure }}</p>
          <p class="mt-3 text-sm text-consoleTextDim">It may already be queued. Retry reuses the same reference and cannot queue a duplicate.</p>
          <Evidence title="Reference" class="mt-3"><span class="break-all font-mono">{{ submissionId }}</span></Evidence>
        </section>
      </div>

      <footer class="payout-footer border-t border-consoleLine bg-consoleSurface">
        <template v-if="step === 'form'">
          <button type="button" class="payout-button text-consoleTextDim" @click="closeDialog">Cancel</button>
          <button type="button" class="payout-button payout-primary ml-auto bg-consoleLink text-consolePage" :disabled="!formValid || !reason.trim()" @click="review">Review payout</button>
        </template>
        <template v-else-if="step === 'confirm'">
          <button type="button" class="payout-button border border-consoleLineStrong text-consoleText" :disabled="sending" @click="back">Back</button>
          <button type="button" class="payout-button payout-primary ml-auto bg-consoleLink text-consolePage" :disabled="!canConfirm" @click="submit">{{ sending ? 'Creating…' : 'Create payout' }}</button>
        </template>
        <button v-else-if="step === 'done'" type="button" class="payout-button payout-primary ml-auto bg-consoleLink text-consolePage" @click="reloadList">Done</button>
        <template v-else>
          <button type="button" class="payout-button text-consoleTextDim" :disabled="sending" @click="closeDialog">Close</button>
          <button type="button" class="payout-button payout-primary ml-auto bg-consoleLink text-consolePage" :disabled="sending" @click="submit">{{ sending ? 'Retrying…' : 'Retry' }}</button>
        </template>
      </footer>
    </dialog>
    </Teleport>
  </template>
</template>
<script setup lang="ts">
import { computed, nextTick, ref, watch } from "vue";
import { Button } from "@/afcl";
import Evidence from "./Evidence.vue";
import LiveUpdates from "./LiveUpdates.vue";
import { formatAssetAmount } from "./exactDecimal";
import { can } from "./can";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import {
  assetOptions,
  errorMessageOf,
  FEE_POLICIES,
  mintSubmissionId,
  notSpendableReason,
  ownAddressWarning,
  payableAmount,
  validateAddress,
  validateAmount,
  validateTag,
  type AssetOption,
  type FeePolicy,
  type OwnAddress,
} from "./withdrawalForm";

const props = defineProps<{ adminUser?: unknown }>();

// The console route and the backend enforce the same keys; these only decide rendering.
const mayCreate = computed(() => can(props.adminUser, "custom:withdrawals.create"));
const mayReadBalance = computed(() => can(props.adminUser, "custom:balances.read"));

type Step = "form" | "confirm" | "done" | "unknown";

const step = ref<Step>("form");
const open = ref(false);
const catalog = ref<AssetOption[]>([]);
const catalogLoaded = ref(false);
const catalogError = ref("");
const assetId = ref<string | null>(null);
const amount = ref("");
const address = ref("");
const tag = ref("");
const feePolicy = ref<FeePolicy>("normal");
const reason = ref("");
const submissionId = ref("");
const sending = ref(false);
const failure = ref("");
const result = ref<{ id: string; status: string } | null>(null);
const available = ref<string | null>(null);
const notSpendable = ref("");
const balanceState = ref<"idle" | "loading" | "ready" | "error">("idle");

const dialog = ref<HTMLDialogElement | null>(null);
const assetInput = ref<HTMLSelectElement | null>(null);
const reviewTitle = ref<HTMLElement | null>(null);

const asset = computed(() => catalog.value.find((option) => option.value === assetId.value) ?? null);
const amountCheck = computed(() => validateAmount(amount.value.trim(), asset.value?.decimals ?? null));
const addressCheck = computed(() => validateAddress(address.value));
const tagCheck = computed(() =>
  asset.value?.usesTag ? validateTag(tag.value.trim()) : { ok: true as const, value: null },
);
// An error shows only once something is typed.
const amountInvalid = computed(() => amount.value.trim() !== "" && !amountCheck.value.ok);
const addressInvalid = computed(() => address.value.trim() !== "" && !addressCheck.value.ok);
const tagInvalid = computed(() => tag.value.trim() !== "" && !tagCheck.value.ok);
const formValid = computed(
  () => asset.value !== null && amountCheck.value.ok && addressCheck.value.ok && tagCheck.value.ok,
);
const canConfirm = computed(() => reason.value.trim() !== "" && !sending.value);
const availableExact = computed(() => (available.value === null ? undefined : available.value));
const availableText = computed(() => {
  if (!asset.value || !mayReadBalance.value) return "";
  if (balanceState.value === "loading" || balanceState.value === "idle") return "Available: …";
  if (balanceState.value === "ready" && available.value !== null) {
    return `Available: ${formatAssetAmount(available.value).text} ${asset.value.symbol}`;
  }
  return "Available: unknown";
});

function closeDialog() {
  if (!sending.value) dialog.value?.close();
}

function reloadList() {
  window.location.reload();
}

type TreasuryRow = { blockchain_id: string; chain_code: string; chain_asset_id: string; standard: string; confirmed_amount: string | null; history_complete: boolean | null };
type LedgerRow = { asset_id: string; confirmed: string; held: string; available: string; spendable: boolean };

let balanceRead: AbortController | undefined;
let again = false;

// quiet = a live re-read: it keeps the shown figure, also on failure, and runs once after a read in flight.
async function readAvailable(quiet = false) {
  if (quiet && balanceRead) { again = true; return; }
  balanceRead?.abort();
  balanceRead = undefined;
  again = false;
  if (!quiet) {
    available.value = null;
    notSpendable.value = "";
    balanceState.value = "idle";
  }
  const option = asset.value;
  if (!option || !mayReadBalance.value) return;
  const id = option.value;
  const controller = (balanceRead = new AbortController());
  if (!quiet) balanceState.value = "loading";
  try {
    const options = { cache: "no-store" as const, signal: AbortSignal.any([controller.signal, AbortSignal.timeout(15000)]) };
    const [chainResponse, ledgerResponse] = await Promise.all([
      fetch("/admin/api/overview/treasury", options),
      fetch(`/admin/api/overview/ledger?network_id=${encodeURIComponent(option.networkId)}`, options),
    ]);
    if (!chainResponse.ok || !ledgerResponse.ok) throw new Error("balances unavailable");
    const [chainBody, ledgerBody] = await Promise.all([chainResponse.json(), ledgerResponse.json()]);
    if (controller.signal.aborted) return;
    const ledger = (ledgerBody.balances ?? []).find((row: LedgerRow) => row.asset_id === id);
    const treasury = (chainBody.treasuries ?? []).find((row: TreasuryRow) => row.chain_asset_id === id);
    const scanned = (chainBody.checkpoints ?? []).some(
      (row: { blockchain_id: string; last_successful_scan_at?: string | null }) =>
        row.blockchain_id === option.networkId && Boolean(row.last_successful_scan_at),
    );
    const reserves = Array.isArray(chainBody.reserves) ? chainBody.reserves : null;
    available.value = payableAmount(ledger, treasury, scanned, reserves);
    notSpendable.value = notSpendableReason(ledger, option, reserves);
    balanceState.value = "ready";
  } catch {
    if (!controller.signal.aborted && (!quiet || balanceState.value !== "ready")) balanceState.value = "error";
  } finally {
    if (balanceRead === controller) {
      balanceRead = undefined;
      if (again) void readAvailable(true);
    }
  }
}

watch(assetId, () => void readAvailable());

async function readAll(collection: "assets" | "networks"): Promise<unknown[]> {
  const items: unknown[] = [];
  let cursor: string | null = null;
  do {
    const query = new URLSearchParams({ limit: "100" });
    if (cursor) query.set("cursor", cursor);
    const response = await fetch(`/admin/api/${collection}?${query}`, { cache: "no-store" });
    const page = await response.json().catch(() => null);
    if (!response.ok) throw new Error(errorMessageOf(page, response.status));
    items.push(...(page?.data ?? []));
    cursor = page?.page?.next_cursor ?? null;
  } while (cursor);
  return items;
}

async function openDialog() {
  step.value = "form";
  assetId.value = null;
  amount.value = "";
  address.value = "";
  tag.value = "";
  feePolicy.value = "normal";
  reason.value = "";
  submissionId.value = "";
  sending.value = false;
  failure.value = "";
  result.value = null;
  catalog.value = [];
  catalogLoaded.value = false;
  catalogError.value = "";
  dialog.value?.showModal();
  open.value = true;
  try {
    const [assets, networks] = await Promise.all([readAll("assets"), readAll("networks")]);
    catalog.value = assetOptions(assets, networks);
  } catch (error: unknown) {
    catalogError.value = `Could not load assets: ${error instanceof Error ? error.message : String(error)}`;
  } finally {
    catalogLoaded.value = true;
  }
}

// Minted once per review: retries reuse it, and going back re-mints, since a changed body under the old key is a 409.
const ownWarning = ref("");

// A payout to one of our own addresses is allowed; the review step says whose it is.
async function checkDestination(networkId: string, address: string): Promise<void> {
  ownWarning.value = "";
  try {
    const query = `network_id=${encodeURIComponent(networkId)}&address=${encodeURIComponent(address)}`;
    const response = await fetch(`/admin/api/withdrawals/destination-check?${query}`, { cache: "no-store" });
    if (response.ok) ownWarning.value = ownAddressWarning((await response.json()) as OwnAddress);
  } catch {
    // No warning when the check is unavailable; the operator still sees the address.
  }
}

function review() {
  if (!formValid.value || reason.value.trim() === "") return;
  submissionId.value = mintSubmissionId();
  failure.value = "";
  step.value = "confirm";
  if (asset.value) void checkDestination(asset.value.networkId, address.value.trim());
  void nextTick(() => reviewTitle.value?.focus());
}

function back() {
  if (sending.value) return;
  step.value = "form";
  failure.value = "";
  void nextTick(() => assetInput.value?.focus());
}

async function submit() {
  const checkedAmount = amountCheck.value;
  const checkedAddress = addressCheck.value;
  const checkedTag = tagCheck.value;
  if (!asset.value || !checkedAmount.ok || !checkedAddress.ok || !checkedTag.ok || !canConfirm.value) return;
  sending.value = true;
  failure.value = "";
  const body = {
    submission_id: submissionId.value,
    asset_id: asset.value.value,
    amount: checkedAmount.value,
    destination: { type: asset.value.destinationType, address: checkedAddress.value, tag: checkedTag.value },
    fee_policy: feePolicy.value,
    reason: reason.value.trim(),
  };
  let response: Response;
  try {
    response = await fetch("/admin/api/withdrawals", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
    });
  } catch {
    // No answer: the backend may have queued it, so Retry resends under the same key.
    failure.value = "The request did not complete.";
    step.value = "unknown";
    sending.value = false;
    return;
  }
  const payload = await response.json().catch(() => null);
  sending.value = false;
  if (response.status === 502 || response.status === 504) {
    // 502/504: the backend was lost mid-call, as uncertain as a fetch that threw.
    failure.value = errorMessageOf(payload, response.status);
    step.value = "unknown";
    return;
  }
  if (!response.ok) {
    failure.value = errorMessageOf(payload, response.status);
    step.value = "confirm";
    return;
  }
  result.value = { id: String(payload?.id ?? ""), status: String(payload?.status ?? "") };
  step.value = "done";
}
</script>

<style scoped>
.payout-dialog { width: min(640px, calc(100vw - 32px)); max-height: calc(100dvh - 32px); margin: auto; padding: 0; border-radius: 6px; }
.payout-dialog[open] { display: flex; flex-direction: column; }
.payout-dialog::backdrop { background: rgb(0 0 0 / 65%); }
.payout-close { display: flex; align-items: center; justify-content: center; width: 32px; height: 32px; flex-shrink: 0; border-radius: 4px; }
.payout-body { min-height: 0; overflow-y: auto; padding: 20px; }
.payout-fields { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 16px; }
.payout-wide { grid-column: 1 / -1; }
.payout-fields label { display: block; margin-bottom: 6px; font-size: 12px; font-weight: 500; }
.payout-fields input, .payout-fields select, .payout-fields textarea { @apply border-consoleFieldEdge bg-consoleSurface text-consoleText; width: 100%; border-width: 1px; border-radius: 4px; padding: 7px 10px; font-size: 13px; line-height: 20px; }
.payout-fields textarea { resize: vertical; }
.payout-fields [aria-invalid="true"] { @apply border-consoleNegative; }
.payout-help { min-height: 18px; margin-top: 6px; font-size: 12px; line-height: 1.45; }
.payout-review { margin-top: 20px; }
.payout-review > div + div { margin-top: 14px; }
.payout-review dt { @apply text-consoleTextDim; margin-bottom: 4px; font-size: 12px; }
.payout-review dd { font-size: 14px; }
.payout-warning { @apply border-l-[3px] border-consoleWarning text-consoleText; padding-left: 12px; }
.payout-footer { display: flex; align-items: center; gap: 12px; flex-shrink: 0; padding: 12px 20px; }
.payout-button { min-height: 36px; padding: 7px 12px; border-radius: 4px; font-size: 13px; }
.payout-primary { font-weight: 600; }
.payout-button:disabled, .payout-close:disabled { opacity: .5; cursor: not-allowed; }
.payout-dialog :focus-visible { @apply outline-consoleLink; outline-style: solid; outline-width: 2px; outline-offset: 3px; }
@media (max-width: 480px) {
  .payout-dialog { width: calc(100vw - 16px); max-height: calc(100dvh - 16px); }
  .payout-body { padding: 12px; }
  .payout-fields { grid-template-columns: minmax(0, 1fr); }
  .payout-button { min-height: 44px; }
}
</style>
