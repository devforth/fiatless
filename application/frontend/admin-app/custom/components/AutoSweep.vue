<template>
  <div v-if="mayRun && state" class="flex items-center gap-2">
    <Dialog v-if="state.lane_enabled" header="Auto sweep" :buttons="buttons">
      <template #trigger>
        <button
          type="button"
          role="switch"
          :aria-checked="state.auto_sweep"
          aria-label="Auto sweep"
          :class="face"
          @click="reset"
        >
          <span aria-hidden="true">Auto sweep</span>
          <span aria-hidden="true" :class="track"><span :class="knob"></span></span>
        </button>
      </template>

      <div class="space-y-3 text-sm text-consoleText">
        <template v-if="state.auto_sweep && !needs.length">
          <p>Deposits stay in customer addresses until you sweep.</p>
          <p>Payouts spend only what the treasury holds.</p>
        </template>
        <label v-if="!needs.length" class="block"
          ><span class="mb-1 block">Reason</span><Input type="text" fullWidth v-model="reason"
        /></label>
        <p v-else>Needs a minimum: {{ needs.join(", ") }}</p>
        <p v-if="error" role="alert" class="text-consoleNegative">{{ error }}</p>
      </div>
    </Dialog>
    <!-- Beside the switch on one line; a phone's bar keeps only Sweep now and the switch. -->
    <span v-if="state.lane_enabled && mayPace" class="max-sm:hidden"
      ><Dialog header="Auto sweep interval" :buttons="paceButtons">
        <template #trigger>
          <button
            type="button"
            :class="[face, 'whitespace-nowrap']"
            :aria-label="`Auto sweep interval: ${intervalText(state.interval_minutes)}`"
            @click="resetPace"
          >
            {{ intervalText(state.interval_minutes) }}
          </button>
        </template>
        <div class="space-y-3 text-sm text-consoleText">
          <p>
            Auto sweep waits this long after a pass before it opens the next one. Sweep now does not wait. 0 sets no
            interval.
          </p>
          <label class="block"
            ><span class="mb-1 block">Minutes</span>
            <input
              v-model.number="minutes"
              type="number"
              min="0"
              :max="MAXIMUM"
              step="1"
              inputmode="numeric"
              required
              class="h-11 w-full rounded-lg border border-consoleLineStrong bg-consoleRaised px-3 text-consoleText"
          /></label>
          <label class="block"
            ><span class="mb-1 block">Reason</span><Input type="text" fullWidth v-model="paceReason"
          /></label>
          <p v-if="paceError" role="alert" class="text-consoleNegative">{{ paceError }}</p>
        </div>
      </Dialog></span
    >
    <template v-else-if="!state.lane_enabled">
      <button
        type="button"
        role="switch"
        :aria-checked="state.auto_sweep"
        aria-label="Auto sweep"
        disabled
        aria-describedby="auto-sweep-not-running"
        :class="[face, 'cursor-not-allowed opacity-60']"
      >
        <span aria-hidden="true">Auto sweep</span>
        <span aria-hidden="true" :class="track"><span :class="knob"></span></span>
      </button>
      <!-- A phone's bar keeps its buttons in view; the switch still reads this out, and Details says Not running. -->
      <span
        id="auto-sweep-not-running"
        class="text-sm text-consoleTextDim max-sm:hidden"
        :title="state.lane_reason ?? undefined"
        >{{ notRunningText(state.lane_reason) }}</span
      >
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import { Dialog, Input } from "@/afcl";
import { can } from "../shared/can";
import { intervalText, notRunningText, setSweepInterval, setSweepSwitch, type SweepState } from "../shared/sweeps";

// `state` is the parent's read of /sweeps/assets; the parent re-reads it on "changed" and on the sweeps topic.
const props = defineProps<{ networkId: string; adminUser?: unknown; state: SweepState | null }>();
const emit = defineEmits<{ (e: "changed"): void }>();

// The console route and the backend enforce the same key; this only decides rendering.
const mayRun = computed(() => can(props.adminUser, "custom:sweeps.run"));

// The S secondary button, with the switch's track inside it.
const face =
  "inline-flex h-11 items-center gap-2 rounded-lg border border-consoleLineStrong bg-consoleRaised px-4 " +
  "text-sm font-semibold text-consoleText focus-visible:outline focus-visible:outline-2 " +
  "focus-visible:outline-offset-2 focus-visible:outline-consoleLinkLoud";
const track = computed(() => [
  "relative inline-block h-6 w-10 rounded-full",
  props.state?.auto_sweep ? "bg-consoleLink" : "bg-consoleTextDim",
]);
const knob = computed(() => [
  "absolute top-1 h-4 w-4 rounded-full bg-consoleShell",
  props.state?.auto_sweep ? "left-5" : "left-1",
]);

const reason = ref("");
const pending = ref(false);
const error = ref("");
const needs = ref<string[]>([]);

function reset() {
  reason.value = "";
  error.value = "";
  needs.value = [];
}

async function submit(dialog: { hide: () => void }) {
  if (pending.value || !props.state) return;
  pending.value = true;
  error.value = "";
  const symbols = new Map(props.state.assets.map((asset) => [asset.id, asset.symbol]));
  try {
    const answer = await setSweepSwitch(props.networkId, !props.state.auto_sweep, reason.value);
    needs.value = answer.needs_minimum.map((id) => symbols.get(id) ?? id);
    emit("changed");
    if (!needs.value.length) dialog.hide();
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : "Could not reach the console.";
  } finally {
    pending.value = false;
  }
}

// A week, as the backend's door allows.
const MAXIMUM = 10080;
const mayPace = computed(() => can(props.adminUser, "custom:sweeps.interval"));
const minutes = ref(0);
const paceReason = ref("");
const paceError = ref("");
const paceValid = computed(() => Number.isInteger(minutes.value) && minutes.value >= 0 && minutes.value <= MAXIMUM);

function resetPace() {
  minutes.value = props.state?.interval_minutes ?? 0;
  paceReason.value = "";
  paceError.value = "";
}

async function submitPace(dialog: { hide: () => void }) {
  if (pending.value || !paceValid.value) return;
  pending.value = true;
  paceError.value = "";
  try {
    await setSweepInterval(props.networkId, minutes.value, paceReason.value);
    emit("changed");
    dialog.hide();
  } catch (cause) {
    paceError.value = cause instanceof Error ? cause.message : "Could not reach the console.";
  } finally {
    pending.value = false;
  }
}

const paceButtons = computed(() => [
  {
    label: "Cancel",
    options: { variant: "secondary" },
    onclick: (dialog: { hide: () => void }): void => dialog.hide(),
  },
  {
    label: "Save",
    options: { disabled: pending.value || !paceValid.value || !paceReason.value.trim(), loader: pending.value },
    onclick: (dialog: { hide: () => void }): void => void submitPace(dialog),
  },
]);

// After the change only Done: there is nothing left to cancel.
const buttons = computed(() =>
  needs.value.length
    ? [{ label: "Done", options: {}, onclick: (dialog: { hide: () => void }): void => dialog.hide() }]
    : [
        {
          label: "Cancel",
          options: { variant: "secondary" },
          onclick: (dialog: { hide: () => void }): void => dialog.hide(),
        },
        {
          label: props.state?.auto_sweep ? "Turn off" : "Turn on",
          options: { disabled: pending.value || !reason.value.trim(), loader: pending.value },
          onclick: (dialog: { hide: () => void }): void => void submit(dialog),
        },
      ],
);
</script>
