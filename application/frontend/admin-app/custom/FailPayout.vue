<template>
  <button type="button" class="whitespace-nowrap text-consoleLink hover:underline" @click="openDialog">Fail payout…</button>
  <Teleport to="body">
    <dialog
      ref="dialog"
      class="fail-dialog border border-consoleLineStrong bg-consolePage text-consoleText"
      :aria-labelledby="`${uid}-title`"
      @cancel="sending && $event.preventDefault()"
      @close="shown = false"
    >
      <template v-if="shown">
        <header class="flex items-center justify-between gap-4 border-b border-consoleLine px-5 py-4">
          <h2 :id="`${uid}-title`" class="text-lg font-semibold">Fail this payout?</h2>
          <button class="fail-close text-consoleTextDim" type="button" aria-label="Close" :disabled="sending" @click="closeDialog">
            <svg viewBox="0 0 16 16" width="16" height="16" fill="none" stroke="currentColor" stroke-width="1.5" aria-hidden="true"><path d="m4 4 8 8M12 4l-8 8" /></svg>
          </button>
        </header>

        <form class="fail-body" @submit.prevent="submit">
          <p class="text-sm">Only for a payout that can never be paid. The merchant is told it failed, and its amount and fee are available again. Nothing is sent.</p>
          <dl class="fail-facts">
            <div><dt>Payout</dt><dd class="font-mono">{{ withdrawalId }}</dd></div>
            <div v-if="amount"><dt>Amount</dt><dd class="font-mono">{{ amount }}</dd></div>
          </dl>

          <label :for="`${uid}-reason`">Reason</label>
          <input :id="`${uid}-reason`" v-model="reason" type="text" required autofocus autocomplete="off" placeholder="Audit only, e.g. the token was delisted" :aria-invalid="reasonError !== ''" :aria-describedby="`${uid}-reason-help`" />
          <p :id="`${uid}-reason-help`" class="fail-help" :class="reasonError ? 'text-consoleNegative' : 'text-consoleTextDim'">{{ reasonError || 'Kept in the audit log with your name.' }}</p>

          <p v-if="failure" role="alert" class="mt-4 text-sm text-consoleNegative">{{ failure }}</p>
        </form>

        <footer class="fail-footer border-t border-consoleLine bg-consoleSurface">
          <button type="button" class="fail-button text-consoleTextDim" :disabled="sending" @click="closeDialog">Cancel</button>
          <button type="button" class="fail-button fail-primary ml-auto bg-consoleNegative text-consolePage" :disabled="!check.ok || sending" @click="submit">{{ sending ? 'Failing…' : 'Fail payout' }}</button>
        </footer>
      </template>
    </dialog>
  </Teleport>
</template>

<script setup lang="ts">
import { computed, nextTick, ref, useId } from "vue";
import { checkCountReason } from "./treasuryCount";
import { failPayoutRefusal, parseFailPayoutSubmission } from "./failPayout";

const props = defineProps<{ withdrawalId: string; amount?: string }>();
// failed: the payout is failed; changed: refused, and the payout may have moved.
const emit = defineEmits<{ (e: "failed"): void; (e: "changed"): void }>();

const uid = useId();
const dialog = ref<HTMLDialogElement | null>(null);
const shown = ref(false);
const reason = ref("");
const sending = ref(false);
const failure = ref("");

const check = computed(() => parseFailPayoutSubmission(props.withdrawalId, { reason: reason.value }));
const reasonError = computed(() => {
  if (reason.value.trim() === "") return "";
  const result = checkCountReason(reason.value);
  return result.ok ? "" : result.error;
});

async function openDialog() {
  shown.value = true;
  reason.value = "";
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
    const response = await fetch(`/admin/api/withdrawals/${encodeURIComponent(props.withdrawalId)}/fail`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ reason: reason.value }),
      cache: "no-store",
      // The backend's check reads every transfer of the payout's asset, which takes long on a busy network.
      signal: AbortSignal.timeout(120000),
    });
    const answer: unknown = await response.json().catch(() => null);
    if (response.ok) {
      sending.value = false;
      dialog.value?.close();
      emit("failed");
      return;
    }
    failure.value = failPayoutRefusal(response.status, answer);
  } catch {
    failure.value = "The request did not complete. Reload the page to see whether the payout failed; a failed payout cannot be failed twice.";
  }
  sending.value = false;
  emit("changed");
}
</script>

<style scoped>
.fail-dialog { width: min(560px, calc(100vw - 32px)); max-height: calc(100dvh - 32px); margin: auto; padding: 0; border-radius: 6px; }
.fail-dialog[open] { display: flex; flex-direction: column; }
.fail-dialog::backdrop { background: rgb(0 0 0 / 65%); }
.fail-close { display: flex; align-items: center; justify-content: center; width: 32px; height: 32px; flex-shrink: 0; border-radius: 4px; }
.fail-body { min-height: 0; overflow-y: auto; padding: 20px; }
.fail-body > label { display: block; margin-top: 16px; margin-bottom: 6px; font-size: 12px; font-weight: 500; }
.fail-body input[type="text"] { @apply border-consoleFieldEdge bg-consoleSurface text-consoleText; width: 100%; border-width: 1px; border-radius: 4px; padding: 7px 10px; font-size: 13px; line-height: 20px; }
.fail-body [aria-invalid="true"] { @apply border-consoleNegative; }
.fail-help { min-height: 18px; margin-top: 6px; font-size: 12px; line-height: 1.45; }
.fail-facts { margin-top: 16px; display: grid; grid-template-columns: max-content 1fr; gap: 6px 16px; font-size: 13px; }
.fail-facts > div { display: contents; }
.fail-facts dt { @apply text-consoleTextDim; }
.fail-facts dd { overflow-wrap: anywhere; }
.fail-footer { display: flex; align-items: center; gap: 12px; flex-shrink: 0; padding: 12px 20px; }
.fail-button { min-height: 36px; padding: 7px 12px; border-radius: 4px; font-size: 13px; }
.fail-primary { font-weight: 600; }
.fail-button:disabled, .fail-close:disabled { opacity: .5; cursor: not-allowed; }
.fail-dialog :focus-visible { @apply outline-consoleLink; outline-style: solid; outline-width: 2px; outline-offset: 3px; }
@media (max-width: 480px) {
  .fail-dialog { width: calc(100vw - 16px); max-height: calc(100dvh - 16px); }
  .fail-body { padding: 12px; }
  .fail-button { min-height: 44px; }
}
</style>
