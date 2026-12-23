<template>
  <!-- A Dialog's trigger is w-full: the span keeps it to the button. -->
  <span class="inline-flex">
    <Dialog
      v-if="mayChange"
      header="Change confirmations"
      class="w-[calc(100vw-2rem)] max-w-[520px]"
      :buttons="buttons"
      :close-by-click-outside="false"
    >
      <template #trigger><button type="button" class="s-link ml-2" @click="open">Change</button></template>
      <div class="space-y-4 text-sm text-consoleText">
        <label class="block"
          >Required confirmations<Input v-model="nextCount" class="mt-1 w-full" type="number" :min="1" :max="1000"
        /></label>
        <label class="block"
          >Reason<Input
            v-model="reason"
            class="mt-1 w-full"
            type="text"
            maxlength="200"
            placeholder="Recorded against this version, permanently"
        /></label>
        <p
          v-if="lowering"
          role="alert"
          class="rounded border border-pillWarningEdge bg-pillWarningFill p-3 text-consoleWarning"
        >
          Lowering the bar credits deposits on less finality. A reorg can still take back money released under the lower
          rule.
        </p>
        <p v-if="error" role="alert" class="text-consoleNegative">{{ error }}</p>
      </div>
    </Dialog>
  </span>
  <span role="status" class="s-good ml-2">{{ saved }}</span>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import { Dialog, Input } from "@/afcl";
import { can } from "../shared/can";
import { consolePost } from "../shared/api";
import type { CatalogNetwork } from "../lib/catalogData";

// `rule` is the parent's read of the network's active rule; the parent re-reads it on "changed".
const props = defineProps<{
  networkId: string;
  rule: NonNullable<CatalogNetwork["confirmation"]>;
  adminUser?: unknown;
}>();
const emit = defineEmits<{ (e: "changed"): void }>();

// The console route enforces the same key; this only decides rendering.
const mayChange = computed(() => can(props.adminUser, "custom:confirmation_policy.configure"));

const nextCount = ref<number | string>("");
const reason = ref("");
const pending = ref(false);
const error = ref("");
const saved = ref("");

const lowering = computed(
  () => Number(nextCount.value) > 0 && Number(nextCount.value) < (props.rule.required_confirmation_count ?? 0),
);
const canSubmit = computed(
  () =>
    !pending.value &&
    reason.value.trim() !== "" &&
    Number.isInteger(Number(nextCount.value)) &&
    Number(nextCount.value) >= 1 &&
    Number(nextCount.value) <= 1000 &&
    Number(nextCount.value) !== props.rule.required_confirmation_count,
);

function open() {
  nextCount.value = props.rule.required_confirmation_count ?? "";
  reason.value = "";
  error.value = "";
  saved.value = "";
}

async function save(dialog: { hide: () => void }) {
  if (!canSubmit.value) return;
  pending.value = true;
  error.value = "";
  try {
    const body = await consolePost<{ version?: unknown } | null>(
      `/networks/${encodeURIComponent(props.networkId)}/confirmation-policy`,
      { required_confirmation_count: Number(nextCount.value), change_reason: reason.value.trim() },
    );
    dialog.hide();
    saved.value = `Version ${body?.version} activated.`;
    emit("changed");
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : "The change could not be submitted.";
  } finally {
    pending.value = false;
  }
}

const buttons = computed(() => [
  {
    label: "Cancel",
    options: { variant: "secondary", disabled: pending.value },
    onclick: (dialog: { hide: () => void }) => dialog.hide(),
  },
  {
    label: `Activate version ${props.rule.version + 1}`,
    options: { disabled: !canSubmit.value, loader: pending.value },
    onclick: (dialog: { hide: () => void }) => save(dialog),
  },
]);
</script>
