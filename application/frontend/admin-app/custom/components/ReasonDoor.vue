<template>
  <!-- One console door that takes a reason: its button (or switch), then the shared case dialog. -->
  <span class="inline-flex">
    <button
      v-if="as !== 'switch'"
      type="button"
      :class="as === 'link' ? 's-link ml-2' : 's-btn'"
      aria-haspopup="dialog"
      @click="open = true"
    >
      {{ label }}
    </button>
    <button
      v-else
      type="button"
      role="switch"
      :aria-checked="switchOn ? 'true' : 'false'"
      :aria-label="label"
      aria-haspopup="dialog"
      :class="face"
      @click="open = true"
    >
      <span v-if="!compact" aria-hidden="true">{{ label }}</span>
      <span
        aria-hidden="true"
        :class="['relative inline-block h-6 w-10 rounded-full', switchOn ? 'bg-consoleLink' : 'bg-consoleTextDim']"
      >
        <span :class="['absolute top-1 h-4 w-4 rounded-full bg-consoleShell', switchOn ? 'left-5' : 'left-1']"></span>
      </span>
    </button>
    <CaseDialog
      v-model:open="open"
      :title="title"
      :facts="facts ?? []"
      :note="note ?? ''"
      :confirm="confirm"
      :done="done"
      :ready="!unready"
      :send="send"
      @done="emit('done')"
    >
      <template v-if="$slots.choice" #choice><slot name="choice" /></template>
      <slot />
    </CaseDialog>
  </span>
</template>

<script setup lang="ts">
import { computed, ref, watch } from "vue";
import CaseDialog from "./CaseDialog.vue";
import { doorRefusal } from "../shared/consoleDoors";
import { SLOW_TIMEOUT_MS, consoleReply } from "../shared/api";

// path: the console route the door posts to; body: what it sends beside the reason; what: the sentence a fresh code's
// dialog shows; unready: what the slots ask for is not given yet; slow: the backend may take two minutes; refusals: the
// door's own words for a refusal. as="switch" draws a switch in the switchOn state (Vue reads an absent boolean prop as
// false, so the shape needs its own prop).
const props = defineProps<{
  label: string;
  title: string;
  path: `/${string}`;
  confirm: string;
  done: string;
  as?: "button" | "link" | "switch";
  body?: Record<string, unknown>;
  facts?: { k: string; v: string; href?: string }[];
  note?: string;
  what?: string;
  unready?: boolean;
  slow?: boolean;
  refusals?: Record<string, string>;
  switchOn?: boolean;
  compact?: boolean;
}>();
const emit = defineEmits<{ (e: "done"): void; (e: "refused"): void; (e: "toggle", open: boolean): void }>();
const open = ref(false);
watch(open, (value) => emit("toggle", value));

// The S secondary button with the switch's track inside, as Auto sweep draws it; a compact one is the track alone.
const face = computed(() => [
  "inline-flex min-h-[44px] items-center gap-2 rounded-lg text-sm font-semibold text-consoleText",
  "focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-consoleLinkLoud",
  props.compact ? "px-1" : "border border-consoleLineStrong bg-consoleRaised px-4",
]);

async function send(reason: string): Promise<string | null> {
  try {
    const reply = await consoleReply(
      "POST",
      props.path,
      { ...props.body, reason },
      { what: props.what, ...(props.slow ? { timeoutMs: SLOW_TIMEOUT_MS } : {}) },
    );
    if (reply.ok) return null;
    emit("refused");
    return doorRefusal(reply.status, reply.body, props.refusals);
  } catch {
    return "The request did not complete. Reload the page to see whether it went through.";
  }
}
</script>
