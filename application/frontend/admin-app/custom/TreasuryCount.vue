<template>
  <button v-if="offer" type="button" class="whitespace-nowrap text-consoleLink hover:underline" @click="openDialog">{{ offer === 'start' ? 'Start counting…' : 'Count…' }}</button>
  <!-- Present before it speaks, and outside the dialog: the page is inert while the dialog is open. -->
  <span role="status" class="block text-xs text-consolePositive">{{ counted }}</span>
  <Teleport to="body">
    <dialog
      ref="dialog"
      class="count-dialog border border-consoleLineStrong bg-consolePage text-consoleText"
      :aria-labelledby="`${uid}-title`"
      @cancel="sending && $event.preventDefault()"
      @close="shown = null"
    >
      <template v-if="shown">
        <header class="flex items-center justify-between gap-4 border-b border-consoleLine px-5 py-4">
          <h2 :id="`${uid}-title`" class="text-lg font-semibold">{{ starting ? `Start counting ${shown.symbol}` : 'Count treasury money' }}</h2>
          <button class="count-close text-consoleTextDim" type="button" aria-label="Close" :disabled="sending" @click="closeDialog">
            <svg viewBox="0 0 16 16" width="16" height="16" fill="none" stroke="currentColor" stroke-width="1.5" aria-hidden="true"><path d="m4 4 8 8M12 4l-8 8" /></svg>
          </button>
        </header>

        <form class="count-body" @submit.prevent="submit">
          <p v-if="starting" class="text-sm">From now on, {{ shown.symbol }} top-ups and outside spends count by themselves.</p>
          <template v-else>
            <p class="break-all font-mono text-2xl font-semibold tabular-nums">{{ shown.gap }} <span class="text-base font-normal text-consoleTextDim">{{ shown.symbol }}</span></p>
            <p class="mt-1 text-sm text-consoleTextDim">The treasury holds this on chain and the ledger does not count it. Counting credits it to the ledger, so payouts can use it.</p>
          </template>
          <dl class="count-facts">
            <div><dt>On chain at the treasury</dt><dd class="font-mono">{{ shown.custody?.treasury }} {{ shown.symbol }}</dd></div>
            <div><dt>Counted by the ledger</dt><dd class="font-mono">{{ shown.counted }} {{ shown.symbol }}</dd></div>
            <div><dt>Read at</dt><dd>Block {{ chainPosition(shown.custody?.position) }} · {{ formatConsoleDateTime(shown.custody?.read_at) }}</dd></div>
          </dl>

          <label :for="`${uid}-reason`">Reason</label>
          <input :id="`${uid}-reason`" v-model="reason" type="text" required autofocus autocomplete="off" :placeholder="starting ? 'Audit only, e.g. the ledger matches the chain' : 'Audit only, e.g. the faucet top-up'" :aria-invalid="reasonError !== ''" :aria-describedby="`${uid}-reason-help`" />
          <p :id="`${uid}-reason-help`" class="count-help" :class="reasonError ? 'text-consoleNegative' : 'text-consoleTextDim'">{{ reasonError || 'Kept in the audit log with your name.' }}</p>

          <template v-if="mode === 'mainnet' && !starting">
            <label :for="`${uid}-typed`">Type {{ shown.gap }} to confirm</label>
            <input :id="`${uid}-typed`" v-model="typed" type="text" inputmode="decimal" autocomplete="off" spellcheck="false" class="font-mono" :aria-invalid="typedWrong" :aria-describedby="`${uid}-typed-help`" />
            <p :id="`${uid}-typed-help`" class="count-help" :class="typedWrong ? 'text-consoleNegative' : 'text-consoleTextDim'">{{ typedWrong ? 'This is not the amount shown.' : 'Mainnet: the amount must be typed back.' }}</p>
          </template>

          <p v-if="failure" role="alert" class="mt-4 text-sm text-consoleNegative">{{ failure }}</p>
        </form>

        <footer class="count-footer border-t border-consoleLine bg-consoleSurface">
          <button type="button" class="count-button text-consoleTextDim" :disabled="sending" @click="closeDialog">Cancel</button>
          <button type="button" class="count-button count-primary ml-auto bg-consoleLink text-consolePage" :disabled="!check.ok || sending" @click="submit">{{ starting ? (sending ? 'Starting…' : 'Start counting') : (sending ? 'Counting…' : 'Count') }}</button>
        </footer>
      </template>
    </dialog>
  </Teleport>
</template>

<script setup lang="ts">
import { computed, nextTick, ref, useId } from "vue";
import { chainPosition } from "./chainStatus";
import { formatConsoleDateTime } from "./consoleDate";
import type { DeploymentMode } from "./deploymentMode";
import { checkCountReason, countBody, countedMessage, countRefusal, parseCountSubmission, typedBack, type CountOffer, type TreasuryAsset } from "./treasuryCount";

// offer: countOffer. The dialog outlives it, so a refresh that closes the gap does not whisk away an open refusal.
const props = defineProps<{ networkId: string; asset: TreasuryAsset; mode: DeploymentMode; offer: CountOffer }>();
// counted: the Count landed; changed: it was refused, and the figures behind it may have moved.
const emit = defineEmits<{ (e: "counted"): void; (e: "changed"): void }>();

const uid = useId();
const dialog = ref<HTMLDialogElement | null>(null);
// What the operator reviews is what is sent: a live refresh does not change an open dialog.
const shown = ref<TreasuryAsset | null>(null);
const reason = ref("");
const typed = ref("");
const sending = ref(false);
const failure = ref("");
// What the last Count credited; kept after the refresh that closes the gap removes the button.
const counted = ref("");
const starting = computed(() => shown.value?.gap_state === "none");

const check = computed(() => shown.value
  ? parseCountSubmission(countBody(props.networkId, shown.value, reason.value, typed.value), props.mode)
  : { ok: false as const, error: "" });
const reasonError = computed(() => {
  if (reason.value.trim() === "") return "";
  const result = checkCountReason(reason.value);
  return result.ok ? "" : result.error;
});
const typedWrong = computed(() => typed.value.trim() !== "" && !typedBack(typed.value, shown.value?.gap ?? ""));

// Rendered before showModal, so focus lands on the reason.
async function openDialog() {
  shown.value = JSON.parse(JSON.stringify(props.asset)) as TreasuryAsset;
  reason.value = "";
  typed.value = "";
  failure.value = "";
  counted.value = "";
  await nextTick();
  dialog.value?.showModal();
}

function closeDialog() {
  if (!sending.value) dialog.value?.close();
}

async function submit() {
  if (!shown.value || !check.value.ok || sending.value) return;
  sending.value = true;
  failure.value = "";
  try {
    const response = await fetch("/admin/api/treasury/counts", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(countBody(props.networkId, shown.value, reason.value, typed.value)),
      cache: "no-store",
      signal: AbortSignal.timeout(30000),
    });
    const body: unknown = await response.json().catch(() => null);
    if (response.ok) {
      const message = countedMessage(body, shown.value.symbol, starting.value);
      sending.value = false;
      dialog.value?.close();
      counted.value = message;
      emit("counted");
      return;
    }
    failure.value = countRefusal(response.status, body);
  } catch {
    failure.value = "The request did not complete. Reload the page to see whether it was counted; a second Count of the same reading is refused.";
  }
  sending.value = false;
  emit("changed");
}
</script>

<style scoped>
.count-dialog { width: min(560px, calc(100vw - 32px)); max-height: calc(100dvh - 32px); margin: auto; padding: 0; border-radius: 6px; }
.count-dialog[open] { display: flex; flex-direction: column; }
.count-dialog::backdrop { background: rgb(0 0 0 / 65%); }
.count-close { display: flex; align-items: center; justify-content: center; width: 32px; height: 32px; flex-shrink: 0; border-radius: 4px; }
.count-body { min-height: 0; overflow-y: auto; padding: 20px; }
.count-body label { display: block; margin-top: 16px; margin-bottom: 6px; font-size: 12px; font-weight: 500; }
.count-body input { @apply border-consoleFieldEdge bg-consoleSurface text-consoleText; width: 100%; border-width: 1px; border-radius: 4px; padding: 7px 10px; font-size: 13px; line-height: 20px; }
.count-body [aria-invalid="true"] { @apply border-consoleNegative; }
.count-help { min-height: 18px; margin-top: 6px; font-size: 12px; line-height: 1.45; }
.count-facts { margin-top: 16px; display: grid; grid-template-columns: max-content 1fr; gap: 6px 16px; font-size: 13px; }
.count-facts > div { display: contents; }
.count-facts dt { @apply text-consoleTextDim; }
.count-facts dd { overflow-wrap: anywhere; }
.count-footer { display: flex; align-items: center; gap: 12px; flex-shrink: 0; padding: 12px 20px; }
.count-button { min-height: 36px; padding: 7px 12px; border-radius: 4px; font-size: 13px; }
.count-primary { font-weight: 600; }
.count-button:disabled, .count-close:disabled { opacity: .5; cursor: not-allowed; }
.count-dialog :focus-visible { @apply outline-consoleLink; outline-style: solid; outline-width: 2px; outline-offset: 3px; }
@media (max-width: 480px) {
  .count-dialog { width: calc(100vw - 16px); max-height: calc(100dvh - 16px); }
  .count-body { padding: 12px; }
  .count-button { min-height: 44px; }
}
</style>
