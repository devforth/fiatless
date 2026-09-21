<template>
  <template v-if="mayCreate">
    <Button @click="openDialog" icon="flowbite:plus-solid">New withdrawal</Button>
    <Teleport to="body">
    <dialog
      ref="dialog"
      class="withdrawal-dialog bg-consolePage text-consoleText border border-consoleLineStrong rounded-md"
      aria-labelledby="withdrawal-title"
      aria-describedby="withdrawal-intro"
      @cancel="sending && $event.preventDefault()"
    >
      <header class="flex items-start justify-between gap-4 border-b border-consoleLine px-5 py-4">
        <div>
          <h2 id="withdrawal-title" class="text-xl font-semibold">New withdrawal</h2>
          <p id="withdrawal-intro" class="mt-1 text-sm text-consoleTextDim">
            Queues a real transfer out of the treasury. Nothing is written until you press Create.
          </p>
        </div>
        <button class="withdrawal-close text-consoleTextDim" type="button" aria-label="Close new withdrawal" :disabled="sending" @click="closeDialog">
          <svg viewBox="0 0 16 16" width="16" height="16" fill="none" stroke="currentColor" stroke-width="1.5" aria-hidden="true"><path d="m4 4 8 8M12 4l-8 8" /></svg>
        </button>
      </header>

      <div class="withdrawal-body">
        <ol aria-label="Withdrawal progress" class="withdrawal-steps text-consoleTextDim">
          <li :aria-current="step === 'form' ? 'step' : undefined" :class="{ 'text-consoleText': step === 'form' }"><span>1</span>Payout details</li>
          <li :aria-current="step === 'confirm' ? 'step' : undefined" :class="{ 'text-consoleText': step === 'confirm' }"><span>2</span>Review and create</li>
          <li :aria-current="step === 'done' || step === 'unknown' ? 'step' : undefined" :class="{ 'text-consoleText': step === 'done' || step === 'unknown' }"><span>3</span>{{ step === 'unknown' ? 'Check result' : 'Queued' }}</li>
        </ol>

        <div v-if="step === 'form' || step === 'confirm'" class="withdrawal-layout">
          <div class="min-w-0">
            <template v-if="step === 'form'">
              <p v-if="catalogError" role="alert" class="mb-3 text-sm text-consoleNegative">{{ catalogError }}</p>
              <p v-else-if="!catalogLoaded" role="status" class="mb-3 text-sm text-consoleTextDim">Loading available assets…</p>
              <p v-else-if="!catalog.length" role="status" class="mb-3 text-sm text-consoleTextDim">No assets are currently enabled for withdrawals.</p>
              <form class="withdrawal-panel bg-consoleSurface border border-consoleLine rounded-md" @submit.prevent="review">
                <h3 class="withdrawal-section bg-consoleRaised border-consoleLineStrong text-consoleTextDim">Payout</h3>
                <div class="withdrawal-fields">
                  <div>
                    <label for="withdrawal-asset">Chain and asset <span class="text-consoleNegative">*</span></label>
                    <select id="withdrawal-asset" ref="assetInput" v-model="assetId" autofocus required :disabled="!catalogLoaded" aria-describedby="withdrawal-asset-help" class="bg-consolePage border-consoleFieldEdge text-consoleText">
                      <option :value="null" disabled>Select an asset</option>
                      <option v-for="option in catalog" :key="option.value" :value="option.value">{{ option.label }}</option>
                    </select>
                    <p id="withdrawal-asset-help" class="withdrawal-help">Only assets enabled for withdrawals are listed.</p>
                  </div>
                  <div class="withdrawal-amount">
                    <label for="withdrawal-amount">Amount <span class="text-consoleNegative">*</span></label>
                    <div class="relative">
                      <input id="withdrawal-amount" v-model="amount" type="text" inputmode="decimal" required placeholder="0.00" autocomplete="off" :aria-invalid="amount.trim() !== '' && !amountCheck.ok" aria-describedby="withdrawal-amount-help" class="font-mono text-right bg-consolePage border-consoleFieldEdge text-consoleText" :style="{ paddingRight: asset ? '5.5rem' : undefined }" />
                      <span v-if="asset" class="absolute right-3 top-2 font-mono text-consoleTextDim">{{ asset.symbol }}</span>
                    </div>
                    <p id="withdrawal-amount-help" class="withdrawal-help" :class="{ 'text-consoleNegative': amount.trim() !== '' && !amountCheck.ok }">{{ amount.trim() !== '' && !amountCheck.ok ? amountCheck.error : 'Enter the exact amount; the balance is checked again when queued.' }}</p>
                  </div>
                </div>

                <h3 class="withdrawal-section bg-consoleRaised border-consoleLineStrong text-consoleTextDim">Destination</h3>
                <div class="withdrawal-fields">
                  <div class="withdrawal-wide">
                    <label for="withdrawal-address">Destination address <span class="text-consoleNegative">*</span></label>
                    <input id="withdrawal-address" v-model="address" type="text" required autocomplete="off" spellcheck="false" :aria-invalid="address.trim() !== '' && !addressCheck.ok" aria-describedby="withdrawal-address-help" class="font-mono bg-consolePage border-consoleFieldEdge text-consoleText" />
                    <p id="withdrawal-address-help" class="withdrawal-help" :class="{ 'text-consoleNegative': address.trim() !== '' && !addressCheck.ok }">{{ address.trim() !== '' && !addressCheck.ok ? addressCheck.error : asset?.destinationType === 'wallet_owner' ? 'Enter the wallet owner address, not a token account.' : 'Use an address on the selected network. The chain validates it before acceptance.' }}</p>
                  </div>
                  <div>
                    <label for="withdrawal-tag">Destination tag</label>
                    <input id="withdrawal-tag" v-model="tag" type="text" inputmode="numeric" :disabled="!asset?.usesTag" :placeholder="asset?.usesTag ? 'Optional' : 'Not applicable'" :aria-invalid="tag.trim() !== '' && !tagCheck.ok" aria-describedby="withdrawal-tag-help" class="font-mono bg-consolePage border-consoleFieldEdge text-consoleText" />
                    <p id="withdrawal-tag-help" class="withdrawal-help" :class="{ 'text-consoleNegative': tag.trim() !== '' && !tagCheck.ok }">{{ tag.trim() !== '' && !tagCheck.ok ? tagCheck.error : asset?.usesTag ? 'For XRPL, include the recipient’s tag if they require one.' : 'Tags apply to XRPL destinations only.' }}</p>
                  </div>
                  <div>
                    <label for="withdrawal-memo">Destination memo</label>
                    <input id="withdrawal-memo" type="text" disabled placeholder="Not supported" aria-describedby="withdrawal-memo-help" class="bg-consolePage border-consoleLineStrong text-consoleTextDim" />
                    <p id="withdrawal-memo-help" class="withdrawal-help">This withdrawal service does not support memos. Use the audit reason below for your own records.</p>
                  </div>
                </div>

                <h3 class="withdrawal-section bg-consoleRaised border-consoleLineStrong text-consoleTextDim">Delivery</h3>
                <div class="withdrawal-fields">
                  <div>
                    <label for="withdrawal-fee">Fee policy</label>
                    <select id="withdrawal-fee" v-model="feePolicy" class="bg-consolePage border-consoleFieldEdge text-consoleText">
                      <option v-for="policy in FEE_POLICIES" :key="policy" :value="policy">{{ policy }}</option>
                    </select>
                  </div>
                  <div>
                    <span class="withdrawal-label">Recorded source</span>
                    <p class="mt-2 font-mono text-sm">Console · treasury</p>
                    <p class="withdrawal-help">Recorded in Audit Events under your account.</p>
                  </div>
                  <div class="withdrawal-wide">
                    <label for="withdrawal-reason">Why this payout <span class="text-consoleNegative">*</span></label>
                    <textarea id="withdrawal-reason" v-model="reason" rows="3" placeholder="Explain why this withdrawal is being made" required aria-describedby="withdrawal-reason-help" class="bg-consolePage border-consoleFieldEdge text-consoleText" />
                    <p id="withdrawal-reason-help" class="withdrawal-help">Kept in Audit Events beside your name. This note is not sent to the recipient.</p>
                  </div>
                </div>
              </form>
            </template>

            <section v-else class="withdrawal-panel bg-consoleSurface border border-consoleLine rounded-md" aria-labelledby="withdrawal-review-title">
              <h3 id="withdrawal-review-title" ref="reviewTitle" tabindex="-1" class="withdrawal-section bg-consoleRaised border-consoleLineStrong text-consoleTextDim">Review this payout</h3>
              <div class="p-5">
                <p class="text-2xl font-mono font-semibold tabular-nums">{{ amount.trim() }} <span class="text-base font-normal text-consoleTextDim">{{ asset?.symbol }}</span></p>
                <p class="mt-1 text-sm text-consoleTextDim">{{ asset?.network }} · from the treasury</p>
                <dl class="withdrawal-review mt-5">
                  <div><dt>Destination address</dt><dd class="font-mono break-all">{{ address.trim() }}</dd></div>
                  <div v-if="asset?.usesTag"><dt>Destination tag</dt><dd class="font-mono">{{ tag.trim() || 'No tag provided — confirm the recipient does not require one.' }}</dd></div>
                  <div><dt>Fee policy</dt><dd>{{ feePolicy }}</dd></div>
                  <div><dt>Idempotency reference</dt><dd class="font-mono break-all">{{ submissionId }}</dd></div>
                  <div><dt>Audit reason</dt><dd class="whitespace-pre-wrap">{{ reason.trim() }}</dd></div>
                </dl>
                <p class="mt-4 text-xs text-consoleTextDim">Retrying this submission uses the same reference and returns the original payout.</p>
                <p v-if="failure" role="alert" class="mt-4 text-sm text-consoleNegative">{{ failure }}</p>
              </div>
            </section>
          </div>

          <aside class="space-y-4">
            <section class="withdrawal-panel bg-consoleSurface border border-consoleLine rounded-md" aria-labelledby="withdrawal-consequences">
              <h3 id="withdrawal-consequences" class="withdrawal-section bg-consoleRaised border-consoleLineStrong text-consoleTextDim">What Create does</h3>
              <ol class="withdrawal-consequences text-consoleTextDim">
                <li>Records your audit reason, queues the withdrawal, and reserves the amount against the ledger balance.</li>
                <li>The outbound worker signs and broadcasts it when the selected network is ready.</li>
                <li>It completes after the network’s confirmation policy is satisfied. A queued payout is not yet paid.</li>
              </ol>
            </section>
            <section class="withdrawal-panel bg-consoleSurface border border-consoleLine rounded-md" aria-labelledby="withdrawal-treasury">
              <h3 id="withdrawal-treasury" class="withdrawal-section bg-consoleRaised border-consoleLineStrong text-consoleTextDim">Treasury<span v-if="asset"> · {{ asset.network }}</span></h3>
              <div class="p-4 text-sm">
                <p v-if="!asset" class="text-consoleTextDim">Select a chain and asset to read its treasury.</p>
                <p v-else-if="balanceLoading" role="status" class="text-consoleTextDim">Reading treasury and ledger balances…</p>
                <template v-else>
                  <p v-if="balanceError" class="text-consoleWarning">{{ balanceError }}</p>
                  <template v-else>
                    <dl class="withdrawal-balances">
                      <div><dt>Chain confirmed</dt><dd class="font-mono" :title="treasuryAmount?.exact">{{ treasuryAmount?.text ?? 'Unavailable' }}<span v-if="treasuryAmount"> {{ asset.symbol }}</span></dd></div>
                      <div><dt>Held</dt><dd class="font-mono">{{ ledger?.held ?? 'Unavailable' }}<span v-if="ledger"> {{ asset.symbol }}</span></dd></div>
                      <div class="border-t border-consoleLine pt-3"><dt>Available</dt><dd class="font-mono font-semibold">{{ ledger?.available ?? 'Unavailable' }}<span v-if="ledger"> {{ asset.symbol }}</span></dd></div>
                    </dl>
                    <p v-if="treasuryNotice" class="mt-3 text-xs text-consoleWarning">{{ treasuryNotice }}</p>
                    <p v-if="ledger?.spendable === false" class="mt-3 text-xs text-consoleNegative">This asset account is not spendable. A payout cannot be queued while its account is frozen or fenced.</p>
                    <p v-if="scannedAt" class="mt-3 text-xs text-consoleTextDim">Chain scanned {{ formatConsoleDateTime(scannedAt) }}.</p>
                    <p v-if="balancesReadAt" class="mt-1 text-xs text-consoleTextDim">Balances read {{ formatConsoleDateTime(balancesReadAt) }}.</p>
                    <p class="mt-3 text-xs text-consoleTextDim">The ledger balance can include unswept deposits. Chain confirmed and ledger available are separate figures; neither guarantees that this transfer can be sent.</p>
                  </template>
                </template>
              </div>
            </section>
            <p class="rounded border border-consoleLineStrong border-l-[3px] border-l-consoleWarning bg-consoleRaised p-4 text-sm text-consoleTextDim"><strong class="text-consoleText">A sent transfer cannot be recalled.</strong> Check the network, amount and full destination address before creating it.</p>
          </aside>
        </div>

        <section v-else-if="step === 'done'" role="status" class="withdrawal-panel bg-consoleSurface border border-consoleLine p-5">
          <h3 class="text-lg font-semibold">Withdrawal {{ result?.status === 'queued' ? 'queued' : 'created' }}</h3>
          <p class="mt-3 text-sm">Withdrawal <span class="font-mono break-all">{{ result?.id }}</span> is <strong>{{ result?.status }}</strong>.</p>
          <p class="mt-2 text-sm text-consoleTextDim">The outbound worker will process the payout. Done refreshes the list with the current status.</p>
        </section>
        <section v-else role="alert" class="withdrawal-panel bg-consoleSurface border border-consoleLine p-5">
          <h3 class="text-lg font-semibold text-consoleWarning">The result is not confirmed</h3>
          <p class="mt-3 text-sm text-consoleNegative">{{ failure }}</p>
          <p class="mt-3 text-sm text-consoleTextDim">The withdrawal may already have been queued. Check the list before doing anything else. Retry sends this exact submission with the same idempotency reference, so it will not queue a second withdrawal.</p>
          <p class="mt-3 font-mono break-all text-sm">{{ submissionId }}</p>
        </section>
      </div>

      <footer class="withdrawal-footer border-t border-consoleLine bg-consoleSurface">
        <template v-if="step === 'form'">
          <button type="button" class="withdrawal-button text-consoleTextDim underline underline-offset-4" @click="closeDialog">Cancel and discard</button>
          <span class="mr-auto text-xs text-consoleTextDim">Nothing here has been written yet.</span>
          <button type="button" class="withdrawal-button withdrawal-primary bg-consoleLink text-consolePage" :disabled="!formValid || !reason.trim()" @click="review">Review withdrawal</button>
        </template>
        <template v-else-if="step === 'confirm'">
          <button type="button" class="withdrawal-button border border-consoleLineStrong text-consoleText" :disabled="sending" @click="back">Back to details</button>
          <span class="mr-auto text-xs text-consoleTextDim">{{ sending ? 'Creating withdrawal…' : 'Review the full destination before confirming.' }}</span>
          <button type="button" class="withdrawal-button withdrawal-primary bg-consoleLink text-consolePage" :disabled="!canConfirm" @click="submit">{{ sending ? 'Creating…' : 'Create withdrawal' }}</button>
        </template>
        <button v-else-if="step === 'done'" type="button" class="withdrawal-button withdrawal-primary ml-auto bg-consoleLink text-consolePage" @click="reloadList">Done</button>
        <template v-else>
          <button type="button" class="withdrawal-button text-consoleTextDim" :disabled="sending" @click="closeDialog">Close</button>
          <button type="button" class="withdrawal-button withdrawal-primary ml-auto bg-consoleLink text-consolePage" :disabled="sending" @click="submit">{{ sending ? 'Retrying…' : 'Retry this submission' }}</button>
        </template>
      </footer>
    </dialog>
    </Teleport>
  </template>
</template>
<script setup lang="ts">
import { computed, nextTick, ref, watch } from "vue";
import { Button } from "@/afcl";
import { formatAssetAmount } from "./exactDecimal";
import { formatConsoleDateTime } from "./consoleDate";
import { can } from "./can";
import {
  assetOptions,
  errorMessageOf,
  FEE_POLICIES,
  mintSubmissionId,
  validateAddress,
  validateAmount,
  validateTag,
  type AssetOption,
  type FeePolicy,
} from "./withdrawalForm";

const props = defineProps<{ adminUser?: unknown }>();

// The console route and the backend enforce the same key; this only decides rendering.
const mayCreate = computed(() => can(props.adminUser, "custom:withdrawals.create"));

type Step = "form" | "confirm" | "done" | "unknown";

const step = ref<Step>("form");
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

const dialog = ref<HTMLDialogElement | null>(null);
const assetInput = ref<HTMLSelectElement | null>(null);
const reviewTitle = ref<HTMLElement | null>(null);
const networkByAsset = ref<Record<string, string>>({});
type TreasuryBalance = { chain_asset_id: string; blockchain_id: string; confirmed_amount: string | null; history_complete: boolean | null };
type AssetBalance = { asset_id: string; held: string; available: string; spendable: boolean };
const treasury = ref<TreasuryBalance | null>(null);
const ledger = ref<AssetBalance | null>(null);
const balanceLoading = ref(false);
const balanceError = ref("");
const scannedAt = ref<string | null>(null);
const balancesReadAt = ref<string | null>(null);
const treasuryNotice = computed(() => !treasury.value
  ? "No treasury balance is available for this asset."
  : treasury.value.history_complete !== true
    ? "Treasury history is incomplete; the chain balance is withheld."
    : !scannedAt.value ? "No successful canonical scan is recorded; the chain balance is withheld." : "");
const treasuryAmount = computed(() => treasuryNotice.value || treasury.value?.confirmed_amount == null
  ? null : formatAssetAmount(treasury.value.confirmed_amount));

const asset = computed(() => catalog.value.find((option) => option.value === assetId.value) ?? null);
const amountCheck = computed(() => validateAmount(amount.value.trim(), asset.value?.decimals ?? null));
const addressCheck = computed(() => validateAddress(address.value));
const tagCheck = computed(() =>
  asset.value?.usesTag ? validateTag(tag.value.trim()) : { ok: true as const, value: null },
);
const formValid = computed(
  () => asset.value !== null && amountCheck.value.ok && addressCheck.value.ok && tagCheck.value.ok,
);
const canConfirm = computed(() => reason.value.trim() !== "" && !sending.value);

function closeDialog() {
  if (!sending.value) dialog.value?.close();
}

function reloadList() {
  window.location.reload();
}

// These are independent sources: ledger availability also includes unswept
// deposits, so it must never be labelled as the treasury's free balance.
watch(assetId, async (id, _previous, onCleanup) => {
  treasury.value = null;
  ledger.value = null;
  scannedAt.value = null;
  balancesReadAt.value = null;
  balanceError.value = "";
  balanceLoading.value = false;
  if (!id) return;
  if (!can(props.adminUser, "wallets:show")) {
    balanceError.value = "Your role cannot read treasury balances.";
    return;
  }
  const controller = new AbortController();
  onCleanup(() => controller.abort());
  balanceLoading.value = true;
  try {
    const options = { cache: "no-store" as const, signal: AbortSignal.any([controller.signal, AbortSignal.timeout(15000)]) };
    const [chainResponse, ledgerResponse] = await Promise.all([
      fetch("/admin/api/overview/treasury", options),
      fetch(`/admin/api/overview/ledger?network_id=${encodeURIComponent(networkByAsset.value[id])}`, options),
    ]);
    if (!chainResponse.ok || !ledgerResponse.ok) throw new Error("Balances could not be read. The service will verify funds when you create the withdrawal.");
    const [chainBody, ledgerBody] = await Promise.all([chainResponse.json(), ledgerResponse.json()]);
    if (controller.signal.aborted) return;
    treasury.value = (chainBody.treasuries ?? []).find((row: TreasuryBalance) => row.chain_asset_id === id) ?? null;
    ledger.value = (ledgerBody.balances ?? []).find((row: AssetBalance) => row.asset_id === id) ?? null;
    scannedAt.value = (chainBody.checkpoints ?? []).find((row: { blockchain_id: string }) => row.blockchain_id === networkByAsset.value[id])?.last_successful_scan_at ?? null;
    balancesReadAt.value = new Date().toISOString();
  } catch (error: unknown) {
    if (!controller.signal.aborted) balanceError.value = error instanceof Error ? error.message : "Balances are unavailable.";
  } finally {
    if (!controller.signal.aborted) balanceLoading.value = false;
  }
});

/** Every page of a catalog collection, through the console's read-only proxy. */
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
  networkByAsset.value = {};
  dialog.value?.showModal();
  try {
    const [assets, networks] = await Promise.all([readAll("assets"), readAll("networks")]);
    const enabledAssets = (assets as Array<{ id: string; network_id: string; capabilities?: { withdraw?: boolean } }>)
      .filter((item) => item.capabilities?.withdraw === true);
    networkByAsset.value = Object.fromEntries(enabledAssets.map((item) => [item.id, item.network_id]));
    catalog.value = assetOptions(enabledAssets, networks);
  } catch (error: unknown) {
    catalogError.value = `Could not load assets: ${error instanceof Error ? error.message : String(error)}`;
  } finally {
    catalogLoaded.value = true;
  }
}

/**
 * The submission id is minted HERE, once, when the operator moves to the
 * confirmation step, and it is the backend's Idempotency-Key from then on: a
 * double-click on Confirm and a retry after a lost response both send it
 * again, and the backend answers with the one withdrawal it already queued.
 * Going back to the form re-mints on the next Review, because a changed body
 * under the old key would be refused as a conflict. api/withdrawals.ts has the
 * full reasoning.
 */
function review() {
  if (!formValid.value || reason.value.trim() === "") return;
  submissionId.value = mintSubmissionId();
  failure.value = "";
  step.value = "confirm";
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
    // Nothing came back, so the backend may have queued it. The operator
    // checks the list first; Retry re-sends this submission under its key.
    failure.value = "The request did not complete.";
    step.value = "unknown";
    sending.value = false;
    return;
  }
  const payload = await response.json().catch(() => null);
  sending.value = false;
  if (response.status === 502 || response.status === 504) {
    // The console (502) or a proxy in front of it (504) lost the backend
    // mid-call: the same uncertainty as a fetch that threw.
    failure.value = errorMessageOf(payload, response.status);
    step.value = "unknown";
    return;
  }
  if (!response.ok) {
    // A refusal, in the backend's (or the console's) words, unchanged.
    failure.value = errorMessageOf(payload, response.status);
    step.value = "confirm";
    return;
  }
  result.value = { id: String(payload?.id ?? ""), status: String(payload?.status ?? "") };
  step.value = "done";
}
</script>

<style scoped>
.withdrawal-dialog { width: min(1060px, calc(100vw - 32px)); max-height: calc(100dvh - 32px); margin: auto; padding: 0; }
.withdrawal-dialog[open] { display: flex; flex-direction: column; }
.withdrawal-dialog::backdrop { background: rgb(0 0 0 / 65%); }
.withdrawal-close { display: flex; align-items: center; justify-content: center; width: 32px; height: 32px; flex-shrink: 0; border-radius: 4px; }
.withdrawal-body { min-height: 0; overflow-y: auto; padding: 20px; }
.withdrawal-steps { display: flex; align-items: center; gap: 24px; margin: 0 0 20px; padding: 0; list-style: none; font-size: 12px; }
.withdrawal-steps li { display: flex; align-items: center; gap: 8px; }
.withdrawal-steps span { display: inline-flex; align-items: center; justify-content: center; width: 24px; height: 24px; border: 1px solid currentColor; border-radius: 50%; }
.withdrawal-steps [aria-current="step"] { font-weight: 600; }
.withdrawal-layout { display: grid; grid-template-columns: minmax(0, 1fr) 300px; gap: 16px; }
.withdrawal-panel { overflow: hidden; border-radius: 6px; }
.withdrawal-section { margin: 0; padding: 10px 16px; border-bottom-width: 1px; font-size: 12px; font-weight: 600; letter-spacing: .06em; text-transform: uppercase; }
.withdrawal-fields { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 16px; padding: 16px; }
.withdrawal-wide, .withdrawal-amount { grid-column: 1 / -1; }
.withdrawal-amount { max-width: 320px; }
.withdrawal-fields label, .withdrawal-label { display: block; margin-bottom: 6px; font-size: 12px; font-weight: 500; letter-spacing: .04em; text-transform: uppercase; }
.withdrawal-fields input, .withdrawal-fields select, .withdrawal-fields textarea { width: 100%; border-width: 1px; border-radius: 4px; padding: 7px 10px; font-size: 13px; line-height: 20px; }
.withdrawal-fields textarea { resize: vertical; }
.withdrawal-fields input:disabled { opacity: .65; }
.withdrawal-fields [aria-invalid="true"] { border-color: #FF8A80; }
.withdrawal-help { margin-top: 6px; font-size: 12px; line-height: 1.45; color: #9AA7B4; }
.withdrawal-help.text-consoleNegative { color: #FF8A80; }
.withdrawal-consequences { margin: 0; padding: 16px 16px 16px 34px; list-style: decimal; font-size: 13px; line-height: 1.55; }
.withdrawal-consequences li + li { margin-top: 10px; }
.withdrawal-balances > div { display: flex; align-items: baseline; justify-content: space-between; gap: 12px; margin-top: 10px; }
.withdrawal-balances dd { text-align: right; overflow-wrap: anywhere; }
.withdrawal-review > div + div { margin-top: 16px; }
.withdrawal-review dt { margin-bottom: 5px; color: #9AA7B4; font-size: 12px; text-transform: uppercase; letter-spacing: .04em; }
.withdrawal-review dd { font-size: 14px; }
.withdrawal-footer { display: flex; align-items: center; gap: 12px; flex-shrink: 0; padding: 12px 20px; }
.withdrawal-button { min-height: 36px; padding: 7px 12px; border-radius: 4px; font-size: 13px; }
.withdrawal-primary { font-weight: 600; }
.withdrawal-button:disabled, .withdrawal-close:disabled { opacity: .5; cursor: not-allowed; }
.withdrawal-dialog :focus-visible { outline: 2px solid #6BA6FF; outline-offset: 3px; }
@media (max-width: 800px) {
  .withdrawal-layout { grid-template-columns: minmax(0, 1fr); }
  .withdrawal-steps { gap: 12px; flex-wrap: wrap; }
  .withdrawal-footer { flex-wrap: wrap; }
}
@media (max-width: 480px) {
  .withdrawal-dialog { width: calc(100vw - 16px); max-height: calc(100dvh - 16px); }
  .withdrawal-body { padding: 12px; }
  .withdrawal-fields { grid-template-columns: minmax(0, 1fr); }
  .withdrawal-button { min-height: 44px; }
  .withdrawal-footer > span { flex-basis: 100%; }
}
</style>
