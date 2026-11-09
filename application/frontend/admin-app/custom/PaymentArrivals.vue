<template>
  <section v-if="arrivals.length || loadError" class="arrivals-panel border border-consoleLine bg-consoleSurface" aria-labelledby="payment-arrivals-title">
    <h2 id="payment-arrivals-title" class="text-base font-semibold">Undecided at customer addresses</h2>
    <p v-if="loadError" role="alert" class="text-sm text-consoleNegative">{{ loadError }}</p>
    <template v-else>
      <p class="text-sm text-consoleTextDim">This payment sent customers an asset their addresses did not request. Nothing of it is credited until you accept it; dismissing credits nothing.</p>
      <div v-for="row in arrivals" :key="row.chain_asset_id" class="arrivals-row">
        <p class="text-sm">{{ row.incidents }} {{ row.incidents === 1 ? 'address holds' : 'addresses hold' }} <span class="font-mono">{{ row.amount }}</span> {{ row.symbol }} undecided<template v-if="row.shared">, {{ row.shared }} of them with <span class="font-mono">{{ row.shared_amount }}</span> {{ row.symbol }} of other payments that is decided with it</template>.</p>
        <div class="arrivals-actions">
          <button type="button" class="text-consoleLink hover:underline" @click="openDialog(row, 'accept')">Accept for the customers…</button>
          <button type="button" class="text-consoleLink hover:underline" @click="openDialog(row, 'dismiss')">Dismiss…</button>
        </div>
      </div>
    </template>
  </section>
  <Teleport to="body">
    <dialog
      ref="dialog"
      class="arrivals-dialog border border-consoleLineStrong bg-consolePage text-consoleText"
      :aria-labelledby="`${uid}-title`"
      @cancel="sending && $event.preventDefault()"
      @close="chosen = null"
    >
      <template v-if="chosen">
        <header class="flex items-center justify-between gap-4 border-b border-consoleLine px-5 py-4">
          <h2 :id="`${uid}-title`" class="text-lg font-semibold">{{ decision === 'accept' ? 'Accept for the customers?' : 'Dismiss these arrivals?' }}</h2>
          <button class="arrivals-close text-consoleTextDim" type="button" aria-label="Close" :disabled="sending" @click="closeDialog">
            <svg viewBox="0 0 16 16" width="16" height="16" fill="none" stroke="currentColor" stroke-width="1.5" aria-hidden="true"><path d="m4 4 8 8M12 4l-8 8" /></svg>
          </button>
        </header>

        <form class="arrivals-body" @submit.prevent="submit">
          <p class="text-sm">{{ decision === 'accept' ? 'Each customer is credited with what is undecided at their address, as a payment, and the merchant is told. It cannot be undone here.' : 'Nothing is credited and the money stays at the addresses. A dismissed arrival cannot be accepted later.' }}</p>
          <dl class="arrivals-facts">
            <div><dt>Addresses</dt><dd>{{ chosen.incidents }}</dd></div>
            <div><dt>Amount</dt><dd class="font-mono">{{ chosen.amount }} {{ chosen.symbol }}</dd></div>
            <div v-if="chosen.shared"><dt>Other payments</dt><dd class="font-mono">{{ chosen.shared_amount }} {{ chosen.symbol }} at {{ chosen.shared }}</dd></div>
          </dl>

          <label :for="`${uid}-reason`">Reason</label>
          <input :id="`${uid}-reason`" v-model="reason" type="text" required autofocus autocomplete="off" placeholder="Audit only, e.g. the merchant confirmed the airdrop" :aria-invalid="reasonError !== ''" :aria-describedby="`${uid}-reason-help`" />
          <p :id="`${uid}-reason-help`" class="arrivals-help" :class="reasonError ? 'text-consoleNegative' : 'text-consoleTextDim'">{{ reasonError || 'Kept in the audit log with your name.' }}</p>

          <p v-if="failure" role="alert" class="mt-4 text-sm text-consoleNegative">{{ failure }}</p>
        </form>

        <footer class="arrivals-footer border-t border-consoleLine bg-consoleSurface">
          <button type="button" class="arrivals-button text-consoleTextDim" :disabled="sending" @click="closeDialog">Cancel</button>
          <button type="button" class="arrivals-button arrivals-primary ml-auto bg-consoleLink text-consolePage" :disabled="!check.ok || sending" @click="submit">{{ sending ? 'Deciding…' : decision === 'accept' ? 'Accept' : 'Dismiss' }}</button>
        </footer>
      </template>
    </dialog>
  </Teleport>
</template>

<script setup lang="ts">
import { computed, nextTick, ref, useId, watch } from "vue";
import { useCoreStore } from "@/stores/core";
import { can } from "./can";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import {
  arrivalsOf, PAYMENT_ARRIVALS_DOOR, parsePaymentArrivalsDecision, paymentArrivalsRefusal, type PaymentArrivals,
} from "./paymentArrivals";
import { checkCountReason } from "./treasuryCount";
import { errorMessageOf } from "./withdrawalForm";

const props = defineProps<{ record?: Record<string, unknown> | null }>();

const core = useCoreStore();
const id = computed(() => String(props.record?.id ?? ""));
const url = computed(() => `${CONSOLE_BASE_URL}/api/transactions/${encodeURIComponent(id.value)}/unrequested-arrivals`);

const uid = useId();
const arrivals = ref<PaymentArrivals[]>([]);
const loadError = ref("");
const dialog = ref<HTMLDialogElement | null>(null);
const chosen = ref<PaymentArrivals | null>(null);
const decision = ref<"accept" | "dismiss">("dismiss");
const reason = ref("");
const sending = ref(false);
const failure = ref("");

const body = () => ({
  chain_asset_id: chosen.value?.chain_asset_id, decision: decision.value, incidents: chosen.value?.incidents,
  amount: chosen.value?.amount, review: chosen.value?.review, reason: reason.value,
});
const check = computed(() => parsePaymentArrivalsDecision(id.value, body()));
const reasonError = computed(() => {
  if (reason.value.trim() === "") return "";
  const result = checkCountReason(reason.value);
  return result.ok ? "" : result.error;
});

// Read only by a role that can decide: the review is the door's own.
async function load() {
  if (!can(core.adminUser, PAYMENT_ARRIVALS_DOOR) || id.value === "") return;
  try {
    const response = await fetch(url.value, { cache: "no-store", signal: AbortSignal.timeout(30000) });
    const answer: unknown = await response.json().catch(() => null);
    const read = response.ok ? arrivalsOf(answer) : null;
    arrivals.value = read ?? [];
    loadError.value = read ? "" : `Undecided arrivals could not be read: ${response.ok ? "the backend sent an unexpected answer" : errorMessageOf(answer, response.status)}`;
  } catch {
    arrivals.value = [];
    loadError.value = "Undecided arrivals could not be read: the request did not complete. Reload the page.";
  }
}

// The show page hands the record in after it loads.
watch(() => props.record?.id, load, { immediate: true });

async function openDialog(row: PaymentArrivals, choice: "accept" | "dismiss") {
  chosen.value = row;
  decision.value = choice;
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
    const response = await fetch(url.value, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body()),
      cache: "no-store",
      signal: AbortSignal.timeout(60000),
    });
    const answer: unknown = await response.json().catch(() => null);
    if (response.ok) {
      window.location.reload();
      return;
    }
    failure.value = paymentArrivalsRefusal(response.status, answer);
  } catch {
    failure.value = "The request did not complete. Reload the page to see whether the arrivals were decided; they are decided once.";
  }
  sending.value = false;
}
</script>

<style scoped>
.arrivals-panel { margin-top: 16px; padding: 16px; border-radius: 6px; display: grid; gap: 8px; }
.arrivals-row { display: grid; gap: 4px; }
.arrivals-actions { display: flex; flex-wrap: wrap; gap: 16px; font-size: 13px; }
.arrivals-dialog { width: min(560px, calc(100vw - 32px)); max-height: calc(100dvh - 32px); margin: auto; padding: 0; border-radius: 6px; }
.arrivals-dialog[open] { display: flex; flex-direction: column; }
.arrivals-dialog::backdrop { background: rgb(0 0 0 / 65%); }
.arrivals-close { display: flex; align-items: center; justify-content: center; width: 32px; height: 32px; flex-shrink: 0; border-radius: 4px; }
.arrivals-body { min-height: 0; overflow-y: auto; padding: 20px; }
.arrivals-body > label { display: block; margin-top: 16px; margin-bottom: 6px; font-size: 12px; font-weight: 500; }
.arrivals-body input[type="text"] { @apply border-consoleFieldEdge bg-consoleSurface text-consoleText; width: 100%; border-width: 1px; border-radius: 4px; padding: 7px 10px; font-size: 13px; line-height: 20px; }
.arrivals-body [aria-invalid="true"] { @apply border-consoleNegative; }
.arrivals-help { min-height: 18px; margin-top: 6px; font-size: 12px; line-height: 1.45; }
.arrivals-facts { margin-top: 16px; display: grid; grid-template-columns: max-content 1fr; gap: 6px 16px; font-size: 13px; }
.arrivals-facts > div { display: contents; }
.arrivals-facts dt { @apply text-consoleTextDim; }
.arrivals-facts dd { overflow-wrap: anywhere; }
.arrivals-footer { display: flex; align-items: center; gap: 12px; flex-shrink: 0; padding: 12px 20px; }
.arrivals-button { min-height: 36px; padding: 7px 12px; border-radius: 4px; font-size: 13px; }
.arrivals-primary { font-weight: 600; }
.arrivals-button:disabled, .arrivals-close:disabled { opacity: .5; cursor: not-allowed; }
.arrivals-dialog :focus-visible { @apply outline-consoleLink; outline-style: solid; outline-width: 2px; outline-offset: 3px; }
@media (max-width: 480px) {
  .arrivals-dialog { width: calc(100vw - 16px); max-height: calc(100dvh - 16px); }
  .arrivals-body { padding: 12px; }
  .arrivals-button { min-height: 44px; }
}
</style>
