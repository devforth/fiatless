<template>
  <span class="inline-flex">
    <Dialog :header="`Re-bind ${name} to this seed?`" :buttons="buttons">
      <template #trigger>
        <button type="button" class="s-btn" @click="reset">Re-bind to this seed…</button>
      </template>

      <div class="space-y-3 text-sm text-consoleText">
        <p>Coins at the old treasury stay there. This seed cannot pay them out until you move them here with the old seed and count them.</p>
        <dl class="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1.5">
          <dt class="s-muted">Old treasury</dt><dd class="m-0 [overflow-wrap:anywhere]">{{ bound }}</dd>
          <dt class="s-muted">New treasury</dt><dd class="m-0 [overflow-wrap:anywhere]">{{ head }}<strong class="rebind-tail">{{ tail }}</strong></dd>
        </dl>
        <label class="block">
          <span class="mb-1 block">Last {{ REBIND_SUFFIX_LENGTH }} characters of the new treasury</span>
          <Input v-model="typed" type="text" autocomplete="off" spellcheck="false" fullWidth :aria-invalid="typedError !== '' ? 'true' : 'false'" />
        </label>
        <p v-if="typedError" class="s-bad">{{ typedError }}</p>
        <label class="block">
          <span class="mb-1 block">Reason</span>
          <Input v-model="reason" type="text" fullWidth placeholder="Audit only, e.g. the first start used another seed" :aria-invalid="reasonError !== '' ? 'true' : 'false'" />
        </label>
        <p :class="reasonError ? 's-bad' : 's-muted'">{{ reasonError || 'Kept in the audit log with your name.' }}</p>
        <p v-if="failure" role="alert" class="s-bad">{{ failure }}</p>
      </div>
    </Dialog>
  </span>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import { Dialog, Input } from "@/afcl";
import { checkCountReason } from "./treasuryCount";
import { REBIND_SUFFIX_LENGTH, parseRebindSubmission, rebindRefusal, rebindSuffix } from "./treasuryBinding";

const props = defineProps<{ networkId: string; name: string; bound: string; derived: string }>();
// rebound: the binding is this seed's now; changed: refused, and the network may have moved.
const emit = defineEmits<{ (e: "rebound"): void; (e: "changed"): void }>();

const typed = ref("");
const reason = ref("");
const sending = ref(false);
const failure = ref("");

const tail = computed(() => rebindSuffix(props.derived));
const head = computed(() => props.derived.slice(0, props.derived.length - tail.value.length));
// The browser checks the typing as the backend does; the backend decides.
const matches = computed(() => typed.value.trim() === tail.value);
const check = computed(() => parseRebindSubmission(props.networkId, { typed_suffix: typed.value, reason: reason.value }));
const typedError = computed(() =>
  typed.value.trim().length >= REBIND_SUFFIX_LENGTH && !matches.value ? "Not the new treasury's last characters" : "");
const reasonError = computed(() => {
  if (reason.value.trim() === "") return "";
  const result = checkCountReason(reason.value);
  return result.ok ? "" : result.error;
});

function reset() {
  typed.value = "";
  reason.value = "";
  failure.value = "";
}

async function submit(dialog: { hide: () => void }) {
  if (!check.value.ok || !matches.value || sending.value) return;
  sending.value = true;
  failure.value = "";
  try {
    const response = await fetch(`/admin/api/treasury-bindings/${encodeURIComponent(props.networkId)}/rebind`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ typed_suffix: typed.value, reason: reason.value }),
      cache: "no-store",
      signal: AbortSignal.timeout(60000),
    });
    const answer: unknown = await response.json().catch(() => null);
    if (response.ok) {
      sending.value = false;
      dialog.hide();
      emit("rebound");
      return;
    }
    failure.value = rebindRefusal(response.status, answer);
  } catch {
    failure.value = "The request did not complete. Reload the page to see whether the treasury was re-bound.";
  }
  sending.value = false;
  emit("changed");
}

const buttons = computed(() => [
  {
    label: "Cancel",
    options: { variant: "secondary", disabled: sending.value },
    onclick: (dialog: { hide: () => void }) => dialog.hide(),
  },
  {
    label: sending.value ? "Re-binding…" : "Re-bind",
    options: { variant: "danger", disabled: !check.value.ok || !matches.value || sending.value, loader: sending.value },
    onclick: (dialog: { hide: () => void }) => void submit(dialog),
  },
]);
</script>

<style scoped>
.rebind-tail { color: #FF8A80; }
</style>
