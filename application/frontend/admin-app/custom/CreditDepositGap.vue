<template>
  <!-- The gap's record page shows the door under the record; Cases opens the dialog from its row (bare). -->
  <section v-if="offered && !bare" class="s-card credit-panel" aria-labelledby="credit-gap-title">
    <h2 id="credit-gap-title" class="credit-title">Chain holds more</h2>
    <button type="button" class="s-btn" aria-haspopup="dialog" @click="open = true">Credit<span class="sr-only"> {{ delta }} {{ symbol }}</span></button>
  </section>
  <CaseDialog v-if="offered" v-model:open="open" title="Credit customer" :facts="shownFacts" note="Credited once. It cannot be undone here."
    confirm="Credit" done="Credited" :ready="check.ok" :send="send" @done="credited">
    <div>
      <label :for="`${uid}-hash`" class="credit-label">Transaction, optional</label>
      <input :id="`${uid}-hash`" v-model="txHash" class="s-field" type="text" autocomplete="off" spellcheck="false" />
    </div>
    <div v-if="mode === 'mainnet'">
      <label :for="`${uid}-typed`" class="credit-label">Type {{ delta }} to confirm</label>
      <input :id="`${uid}-typed`" v-model="typed" class="s-field" type="text" inputmode="decimal" autocomplete="off" spellcheck="false"
        :aria-invalid="typedWrong" />
    </div>
  </CaseDialog>
</template>

<script setup lang="ts">
import { computed, ref, useId, watch } from "vue";
import { useCoreStore } from "@/stores/core";
import CaseDialog from "./CaseDialog.vue";
import { resolveDeploymentMode } from "./deploymentMode";
import { depositGapCreditRefusal, offersDepositGapCredit, parseDepositGapCredit } from "./depositGapCredit";
import { typedBack } from "./treasuryCount";

const props = defineProps<{
  record?: Record<string, unknown> | null;
  meta?: { mode?: unknown } | null;
  bare?: boolean;
  facts?: { k: string; v: string }[];
}>();
const open = defineModel<boolean>("open", { default: false });
const emit = defineEmits<{ (e: "done"): void }>();

const core = useCoreStore();
const uid = useId();
const mode = computed(() => resolveDeploymentMode(props.meta));
const offered = computed(() => offersDepositGapCredit(core.adminUser, props.record));
const delta = computed(() => String(props.record?.delta ?? ""));
const symbol = computed(() => String(props.record?.symbol ?? ""));
const id = computed(() => String(props.record?.id ?? ""));
const shownFacts = computed(() => props.facts ?? [
  { k: "Customer", v: String(props.record?.customer ?? "") },
  { k: "Amount", v: `${delta.value} ${symbol.value}`.trim() },
  { k: "Read at block", v: String(props.record?.position ?? "") },
]);

const txHash = ref("");
const typed = ref("");
const done = ref(false);
watch(open, (value) => {
  if (value) {
    txHash.value = "";
    typed.value = "";
  } else if (done.value && !props.bare) {
    // The record under the dialog is stale once credited.
    window.location.reload();
  }
});

const body = (reason: string) => ({ expected_delta: delta.value, reason, tx_hash: txHash.value, typed_amount: typed.value });
// The reason is the dialog's to check; the rest is this door's own rule, the same one the route runs.
const check = computed(() => parseDepositGapCredit(id.value, body("reason"), mode.value));
const typedWrong = computed(() => typed.value.trim() !== "" && !typedBack(typed.value, delta.value));

function credited() {
  done.value = true;
  emit("done");
}

async function send(reason: string): Promise<string | null> {
  const parsed = parseDepositGapCredit(id.value, body(reason), mode.value);
  if (!parsed.ok) return parsed.error;
  try {
    const response = await fetch(`/admin/api/deposit-gaps/${encodeURIComponent(id.value)}/credit`, {
      method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body(reason)), cache: "no-store",
      signal: AbortSignal.timeout(30000),
    });
    if (response.ok) return null;
    return depositGapCreditRefusal(response.status, await response.json().catch(() => null));
  } catch {
    return "The request did not complete. Reload the page to see whether the gap was credited; a gap is credited once.";
  }
}
</script>

<style scoped>
.credit-panel { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 8px 16px; margin-top: 16px; padding: 12px 16px;
  color: #E9EEF4; font-size: 14px; line-height: 20px; }
.credit-title { margin: 0; font-size: 14px; line-height: 20px; font-weight: 600; }
.credit-label { display: block; margin: 0 0 4px; color: #9AA7B4; }
</style>
