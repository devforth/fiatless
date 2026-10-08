<template>
  <section v-if="offered" class="credit-panel border border-consoleLine bg-consoleSurface" aria-labelledby="credit-gap-title">
    <h2 id="credit-gap-title" class="text-base font-semibold">Credit the customer</h2>
    <p class="text-sm text-consoleTextDim">The address holds {{ delta }} {{ symbol }} on chain that no decoded deposit accounts for. Crediting it posts it to the ledger and tells the merchant; on every network but Bitcoin a sweep then moves it with the address's other funds.</p>
    <button type="button" class="credit-open text-consoleLink hover:underline" @click="openDialog">Credit {{ delta }} {{ symbol }}…</button>
  </section>
  <Teleport to="body">
    <dialog
      ref="dialog"
      class="credit-dialog border border-consoleLineStrong bg-consolePage text-consoleText"
      :aria-labelledby="`${uid}-title`"
      @cancel="sending && $event.preventDefault()"
      @close="shown = false"
    >
      <template v-if="shown">
        <header class="flex items-center justify-between gap-4 border-b border-consoleLine px-5 py-4">
          <h2 :id="`${uid}-title`" class="text-lg font-semibold">Credit this deposit gap?</h2>
          <button class="credit-close text-consoleTextDim" type="button" aria-label="Close" :disabled="sending" @click="closeDialog">
            <svg viewBox="0 0 16 16" width="16" height="16" fill="none" stroke="currentColor" stroke-width="1.5" aria-hidden="true"><path d="m4 4 8 8M12 4l-8 8" /></svg>
          </button>
        </header>

        <form class="credit-body" @submit.prevent="submit">
          <p class="text-sm">Credit only money you found on chain that was sent to this customer. It is credited once and cannot be undone here.</p>
          <dl class="credit-facts">
            <div><dt>Customer</dt><dd>{{ record?.customer }}</dd></div>
            <div><dt>Amount</dt><dd class="font-mono">{{ delta }} {{ symbol }}</dd></div>
            <div><dt>Read at block</dt><dd class="font-mono">{{ record?.position }}</dd></div>
          </dl>

          <label :for="`${uid}-reason`">Reason</label>
          <input :id="`${uid}-reason`" v-model="reason" type="text" required autofocus autocomplete="off" placeholder="Audit only, e.g. an internal transfer the explorer shows" :aria-invalid="reasonError !== ''" :aria-describedby="`${uid}-reason-help`" />
          <p :id="`${uid}-reason-help`" class="credit-help" :class="reasonError ? 'text-consoleNegative' : 'text-consoleTextDim'">{{ reasonError || 'Kept in the audit log with your name.' }}</p>

          <label :for="`${uid}-hash`">Transaction (optional)</label>
          <input :id="`${uid}-hash`" v-model="txHash" type="text" autocomplete="off" spellcheck="false" class="font-mono" :aria-describedby="`${uid}-hash-help`" />
          <p :id="`${uid}-hash-help`" class="credit-help text-consoleTextDim">The transaction the money came in, if you found it. The merchant receives it.</p>

          <template v-if="mode === 'mainnet'">
            <label :for="`${uid}-typed`">Type {{ delta }} to confirm</label>
            <input :id="`${uid}-typed`" v-model="typed" type="text" inputmode="decimal" autocomplete="off" spellcheck="false" class="font-mono" :aria-invalid="typedWrong" :aria-describedby="`${uid}-typed-help`" />
            <p :id="`${uid}-typed-help`" class="credit-help" :class="typedWrong ? 'text-consoleNegative' : 'text-consoleTextDim'">{{ typedWrong ? 'This is not the amount shown.' : 'Mainnet: the amount must be typed back.' }}</p>
          </template>

          <p v-if="failure" role="alert" class="mt-4 text-sm text-consoleNegative">{{ failure }}</p>
        </form>

        <footer class="credit-footer border-t border-consoleLine bg-consoleSurface">
          <button type="button" class="credit-button text-consoleTextDim" :disabled="sending" @click="closeDialog">Cancel</button>
          <button type="button" class="credit-button credit-primary ml-auto bg-consoleLink text-consolePage" :disabled="!check.ok || sending" @click="submit">{{ sending ? 'Crediting…' : 'Credit' }}</button>
        </footer>
      </template>
    </dialog>
  </Teleport>
</template>

<script setup lang="ts">
import { computed, nextTick, ref, useId } from "vue";
import { useCoreStore } from "@/stores/core";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { resolveDeploymentMode } from "./deploymentMode";
import { depositGapCreditRefusal, offersDepositGapCredit, parseDepositGapCredit } from "./depositGapCredit";
import { checkCountReason, typedBack } from "./treasuryCount";

const props = defineProps<{ record?: Record<string, unknown> | null; meta?: { mode?: unknown } | null }>();

const core = useCoreStore();
const mode = computed(() => resolveDeploymentMode(props.meta));
const offered = computed(() => offersDepositGapCredit(core.adminUser, props.record));
const delta = computed(() => String(props.record?.delta ?? ""));
const symbol = computed(() => String(props.record?.symbol ?? ""));
const id = computed(() => String(props.record?.id ?? ""));

const uid = useId();
const dialog = ref<HTMLDialogElement | null>(null);
const shown = ref(false);
const reason = ref("");
const txHash = ref("");
const typed = ref("");
const sending = ref(false);
const failure = ref("");

const body = () => ({ expected_delta: delta.value, reason: reason.value, tx_hash: txHash.value, typed_amount: typed.value });
const check = computed(() => parseDepositGapCredit(id.value, body(), mode.value));
const reasonError = computed(() => {
  if (reason.value.trim() === "") return "";
  const result = checkCountReason(reason.value);
  return result.ok ? "" : result.error;
});
const typedWrong = computed(() => typed.value.trim() !== "" && !typedBack(typed.value, delta.value));

async function openDialog() {
  shown.value = true;
  reason.value = "";
  txHash.value = "";
  typed.value = "";
  failure.value = "";
  await nextTick();
  dialog.value?.showModal();
}

function closeDialog() {
  if (!sending.value) dialog.value?.close();
}

async function submit() {
  if (!check.value.ok || sending.value) return;
  sending.value = true;
  failure.value = "";
  try {
    const response = await fetch(`${CONSOLE_BASE_URL}/api/deposit-gaps/${encodeURIComponent(id.value)}/credit`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body()),
      cache: "no-store",
      signal: AbortSignal.timeout(30000),
    });
    const answer: unknown = await response.json().catch(() => null);
    if (response.ok) {
      window.location.reload();
      return;
    }
    failure.value = depositGapCreditRefusal(response.status, answer);
  } catch {
    failure.value = "The request did not complete. Reload the page to see whether the gap was credited; a gap is credited once.";
  }
  sending.value = false;
}
</script>

<style scoped>
.credit-panel { margin-top: 16px; padding: 16px; border-radius: 6px; display: grid; gap: 8px; }
.credit-open { justify-self: start; font-size: 13px; }
.credit-dialog { width: min(560px, calc(100vw - 32px)); max-height: calc(100dvh - 32px); margin: auto; padding: 0; border-radius: 6px; }
.credit-dialog[open] { display: flex; flex-direction: column; }
.credit-dialog::backdrop { background: rgb(0 0 0 / 65%); }
.credit-close { display: flex; align-items: center; justify-content: center; width: 32px; height: 32px; flex-shrink: 0; border-radius: 4px; }
.credit-body { min-height: 0; overflow-y: auto; padding: 20px; }
.credit-body > label { display: block; margin-top: 16px; margin-bottom: 6px; font-size: 12px; font-weight: 500; }
.credit-body input[type="text"] { @apply border-consoleFieldEdge bg-consoleSurface text-consoleText; width: 100%; border-width: 1px; border-radius: 4px; padding: 7px 10px; font-size: 13px; line-height: 20px; }
.credit-body [aria-invalid="true"] { @apply border-consoleNegative; }
.credit-help { min-height: 18px; margin-top: 6px; font-size: 12px; line-height: 1.45; }
.credit-facts { margin-top: 16px; display: grid; grid-template-columns: max-content 1fr; gap: 6px 16px; font-size: 13px; }
.credit-facts > div { display: contents; }
.credit-facts dt { @apply text-consoleTextDim; }
.credit-facts dd { overflow-wrap: anywhere; }
.credit-footer { display: flex; align-items: center; gap: 12px; flex-shrink: 0; padding: 12px 20px; }
.credit-button { min-height: 36px; padding: 7px 12px; border-radius: 4px; font-size: 13px; }
.credit-primary { font-weight: 600; }
.credit-button:disabled, .credit-close:disabled { opacity: .5; cursor: not-allowed; }
.credit-dialog :focus-visible { @apply outline-consoleLink; outline-style: solid; outline-width: 2px; outline-offset: 3px; }
@media (max-width: 480px) {
  .credit-dialog { width: calc(100vw - 16px); max-height: calc(100dvh - 16px); }
  .credit-body { padding: 12px; }
  .credit-button { min-height: 44px; }
}
</style>
