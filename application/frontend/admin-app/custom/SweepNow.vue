<template>
  <Dialog v-if="mayRun" header="Sweep now" :buttons="buttons">
    <template #trigger>
      <Button variant="secondary" @click="reset">Sweep now</Button>
    </template>

    <div class="space-y-3 text-sm text-consoleText">
      <p class="m-0">Starts a sweep of {{ record.name }} now.</p>
      <ul v-if="sessions.length" role="list" class="m-0 list-none space-y-1 p-0 tabular-nums">
        <li v-for="session in sessions" :key="session.id">
          {{ symbols?.[session.chain_asset_id] ?? session.asset_key }} · {{ session.state }} · {{ date(session.opened_at) }}
        </li>
      </ul>
      <p v-if="refusal" role="alert" class="s-warn m-0" :title="refusal.reason">Refused: {{ refusal.message }}</p>
      <p v-if="error" role="alert" class="s-bad m-0">{{ error }}</p>
    </div>
  </Dialog>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import { Button, Dialog } from "@/afcl";
import { can } from "./can";
import { formatConsoleDateTime } from "./consoleDate";
import { openSweepSession, SweepRefusedError, type SweepSession } from "./sweeps";

// `record` is a blockchains row; `symbols` maps chain asset ids to symbols.
const props = defineProps<{
  record: { id: string; name?: string };
  adminUser?: unknown;
  symbols?: Record<string, string>;
}>();
const emit = defineEmits<{ (e: "opened", sessions: SweepSession[]): void }>();

// The console route and the backend enforce the same key; this only decides rendering.
const mayRun = computed(() => can(props.adminUser, "custom:sweeps.run"));

const pending = ref(false);
const sessions = ref<SweepSession[]>([]);
const refusal = ref<{ reason: string; message: string } | null>(null);
const error = ref("");

const date = (value: unknown) => formatConsoleDateTime(value);

function reset() {
  sessions.value = [];
  refusal.value = null;
  error.value = "";
}

async function run() {
  if (pending.value) return;
  pending.value = true;
  reset();
  try {
    const opened = await openSweepSession(props.record.id);
    sessions.value = opened.sessions;
    emit("opened", opened.sessions);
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
    label: sessions.value.length ? "Started" : "Run sweep",
    options: { disabled: pending.value || sessions.value.length > 0, loader: pending.value },
    onclick: () => void run(),
  },
]);
</script>
