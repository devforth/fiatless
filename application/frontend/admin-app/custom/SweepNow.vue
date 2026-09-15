<template>
  <Dialog v-if="mayRun" ref="dialog" header="Sweep now" :buttons="buttons">
    <template #trigger>
      <Button variant="secondary" :title="`Open a consolidation session on ${networkName} now`" @click="reset">
        Sweep now
      </Button>
    </template>

    <div class="space-y-3 text-sm">
      <p>
        <strong>{{ networkName }}</strong>: opens a consolidation session now instead of at the lane's
        next poll. The lane sweeps every enabled asset above its threshold to the treasury, on its own
        schedule; nothing is signed or sent from this dialog.
      </p>
      <p class="text-gray-500 dark:text-gray-400">
        If a session is already open it is shown instead of opening a second one. The request is
        recorded against your name in the console audit trail before it is attempted.
      </p>

      <div v-if="sessions.length" class="rounded border border-gray-300 p-3 dark:border-gray-600">
        <p class="font-medium">{{ sessions.length === 1 ? "Session open" : "Sessions open" }}</p>
        <ul class="mt-1 space-y-1">
          <li v-for="session in sessions" :key="session.id" class="tabular-nums">
            <code :title="session.id">{{ shortId(session.id) }}</code>
            · {{ session.asset_key }} · {{ session.state }} · opened {{ date(session.opened_at) }}
          </li>
        </ul>
      </div>
      <p v-if="refusal" class="rounded border border-amber-300 p-3 text-amber-800 dark:border-amber-600 dark:text-amber-300">
        Refused: <code>{{ refusal.reason }}</code> — {{ refusal.message }}
      </p>
      <p v-if="error" class="text-red-700 dark:text-red-300">{{ error }}</p>
    </div>
  </Dialog>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import { Button, Dialog } from "@/afcl";
import { can } from "./can";
import { formatConsoleDateTime } from "./consoleDate";
import { openSweepSession, shortId, SweepRefusedError, type SweepSession } from "./sweeps";

// `record` is the blockchains row: from the list's action cell
// (customActionIcons) or from SweepPanel on the network's own page.
const props = defineProps<{
  record: Record<string, any>;
  meta?: unknown;
  resource?: unknown;
  adminUser?: unknown;
  updateRecords?: () => void;
}>();
const emit = defineEmits<{ (e: "opened", sessions: SweepSession[]): void }>();

// The console route and the backend enforce the same key; this only decides rendering.
const mayRun = computed(() => can(props.adminUser, "custom:sweeps.run"));

const networkName = computed(() => {
  const name = String(props.record?.name ?? "this network");
  const network = props.record?.network ? ` (${props.record.network})` : "";
  return `${name}${network}`;
});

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
  const networkId = props.record?.id;
  if (!networkId) {
    error.value = "This row has no network id.";
    return;
  }
  pending.value = true;
  refusal.value = null;
  error.value = "";
  try {
    const opened = await openSweepSession(String(networkId));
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
    label: sessions.value.length ? "Opened" : "Open session",
    options: { disabled: pending.value || sessions.value.length > 0, loader: pending.value },
    onclick: () => void run(),
  },
  {
    label: "Close",
    options: { variant: "secondary" },
    onclick: (dialog: { hide: () => void }) => dialog.hide(),
  },
]);
</script>
