<template>
  <Dialog v-if="mayRun" header="Sweep now" :buttons="buttons">
    <template #trigger>
      <Button variant="secondary" @click="reset">Sweep now</Button>
    </template>

    <div class="space-y-3 text-sm text-consoleText">
      <p class="m-0">Starts a sweep of {{ record.name }} now.</p>
      <div v-if="answer" role="status" class="space-y-1">
        <p class="m-0">{{ answer.started }}</p>
        <p v-if="answer.reasons" class="s-muted m-0">{{ answer.reasons }}</p>
      </div>
      <p v-if="refusal" role="alert" class="s-warn m-0" :title="refusal.reason">Refused: {{ refusal.message }}</p>
      <p v-if="error" role="alert" class="s-bad m-0">{{ error }}</p>
    </div>
  </Dialog>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import { Button, Dialog } from "@/afcl";
import { can } from "../shared/can";
import { sweepNow, sweepNowText, SweepRefusedError } from "../shared/sweeps";

// `record` is a blockchains row.
const props = defineProps<{
  record: { id: string; name?: string };
  adminUser?: unknown;
}>();
const emit = defineEmits<{ (e: "opened"): void }>();

// The console route and the backend enforce the same key; this only decides rendering.
const mayRun = computed(() => can(props.adminUser, "custom:sweeps.run"));

const pending = ref(false);
const answer = ref<{ started: string; reasons: string } | null>(null);
const refusal = ref<{ reason: string; message: string } | null>(null);
const error = ref("");

function reset() {
  answer.value = null;
  refusal.value = null;
  error.value = "";
}

async function run() {
  if (pending.value) return;
  pending.value = true;
  reset();
  try {
    answer.value = sweepNowText(await sweepNow(props.record.id));
    emit("opened");
  } catch (cause) {
    if (cause instanceof SweepRefusedError) {
      refusal.value = { reason: cause.reason, message: cause.message };
    } else {
      error.value = cause instanceof Error ? cause.message : "Could not reach the console.";
    }
  } finally {
    pending.value = false;
  }
}

const buttons = computed(() => [
  {
    label: "Close",
    options: { variant: "secondary" },
    onclick: (dialog: { hide: () => void }) => dialog.hide(),
  },
  {
    label: "Run sweep",
    options: { disabled: pending.value || answer.value !== null, loader: pending.value },
    onclick: () => void run(),
  },
]);
</script>
