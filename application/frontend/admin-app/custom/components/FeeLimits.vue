<template>
  <Dialog
    v-if="mayChange"
    header="Fee limits"
    class="w-[calc(100vw-2rem)] max-w-[480px]"
    :buttons="buttons"
    :close-by-click-outside="false"
  >
    <template #trigger><button type="button" class="s-link ml-2" @click="open">Change</button></template>
    <div class="space-y-4 text-sm text-consoleText">
      <p class="m-0">
        The most one payout or sweep may spend in network fees. One priced above them waits for fees to fall; a payout
        that needs more than Max gas fails.
      </p>
      <label class="block"
        ><span class="mb-1 block">Max gas</span><Input v-model="input.gas" type="text" inputmode="numeric" fullWidth
      /></label>
      <label class="block"
        ><span class="mb-1 block">Max gas price, gwei</span
        ><Input v-model="input.gwei" type="text" inputmode="decimal" fullWidth
      /></label>
      <label class="block"
        ><span class="mb-1 block">Max fee per payout, {{ symbol }}</span
        ><Input v-model="input.total" type="text" inputmode="decimal" fullWidth
      /></label>
      <details class="space-y-3">
        <summary class="cursor-pointer py-3 leading-5">Estimation</summary>
        <label class="block"
          ><span class="mb-1 block">Gas limit, % of the estimate</span
          ><Input v-model="estimation.gas" type="text" inputmode="decimal" fullWidth
        /></label>
        <label class="block"
          ><span class="mb-1 block">Base fee, % of the latest block's</span
          ><Input v-model="estimation.base" type="text" inputmode="decimal" fullWidth
        /></label>
        <fieldset class="m-0 border-0 p-0">
          <legend class="mb-1">Priority fee, % of the node's</legend>
          <div class="flex gap-2">
            <label v-for="speed in SPEEDS" :key="speed.id" class="block min-w-0 flex-1"
              ><span class="mb-1 block">{{ speed.label }}</span
              ><Input v-model="estimation[speed.id]" type="text" inputmode="decimal" fullWidth
            /></label>
          </div>
        </fieldset>
      </details>
      <label class="block"
        ><span class="mb-1 block">Reason</span><Input v-model="reason" type="text" maxlength="200" fullWidth
      /></label>
      <p v-if="saved" role="status" class="s-good m-0 font-semibold">{{ saved }}</p>
      <p v-else class="s-muted m-0">Applies when the api restarts.</p>
      <p v-if="error" role="alert" class="s-bad m-0">{{ error }}</p>
    </div>
  </Dialog>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import { Dialog, Input } from "@/afcl";
import { can } from "../shared/can";
import { consolePost } from "../shared/api";
import {
  FEE_POLICY_DOOR,
  estimationInput,
  estimationPayload,
  feeLimitsInput,
  feeLimitsPayload,
  type FeePolicy,
} from "../lib/feeLimits";

// `policy` is the parent's read of the network's newest revision; the parent re-reads it on "changed".
const props = defineProps<{ networkId: string; symbol: string; policy: FeePolicy | null; adminUser?: unknown }>();
const emit = defineEmits<{ (e: "changed"): void }>();

// The console route and the backend enforce the same key; this only decides rendering.
const mayChange = computed(() => can(props.adminUser, FEE_POLICY_DOOR));

const input = ref(feeLimitsInput(null));
const estimation = ref(estimationInput(null));
const SPEEDS = [
  { id: "slow", label: "Slow" },
  { id: "normal", label: "Normal" },
  { id: "fast", label: "Fast" },
] as const;
const reason = ref("");
const pending = ref(false);
const error = ref("");
const saved = ref("");

function open() {
  input.value = feeLimitsInput(props.policy);
  estimation.value = estimationInput(props.policy);
  reason.value = "";
  error.value = "";
  saved.value = "";
}

async function save() {
  const built = feeLimitsPayload(input.value, props.symbol);
  if ("error" in built) {
    error.value = built.error;
    return;
  }
  const estimated = estimationPayload(estimation.value);
  if ("error" in estimated) {
    error.value = estimated.error;
    return;
  }
  pending.value = true;
  error.value = "";
  try {
    const body = await consolePost<{ revision?: unknown } | null>(
      `/networks/${encodeURIComponent(props.networkId)}/fee-policy`,
      { ...built.payload, ...estimated.payload, change_reason: reason.value.trim() },
    );
    saved.value = `Saved as revision ${body?.revision}. It applies when the api restarts.`;
    emit("changed");
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : "Could not reach the console.";
  } finally {
    pending.value = false;
  }
}

// After a save only Done: there is nothing left to cancel.
const buttons = computed(() =>
  saved.value
    ? [{ label: "Done", options: {}, onclick: (dialog: { hide: () => void }) => dialog.hide() }]
    : [
        {
          label: "Cancel",
          options: { variant: "secondary", disabled: pending.value },
          onclick: (dialog: { hide: () => void }) => dialog.hide(),
        },
        {
          label: "Save",
          options: { disabled: pending.value || !reason.value.trim(), loader: pending.value },
          onclick: () => void save(),
        },
      ],
);
</script>
