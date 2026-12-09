<template>
  <!-- A 44px copy target; the status beside it is the live region, outside the button so it is announced. With shown,
       the value itself is the target, on a 20px text line; with icon, a bare copy icon after a value drawn beside it. -->
  <span v-if="icon" class="inline-flex flex-none items-center">
    <button
      type="button"
      class="s-copy-icon"
      :aria-label="`${state === 'copied' ? 'Copied' : 'Copy'} ${what}`"
      :title="value"
      @click="copy"
    >
      <svg
        width="16"
        height="16"
        viewBox="0 0 24 24"
        fill="none"
        stroke="currentColor"
        stroke-width="2"
        stroke-linecap="round"
        stroke-linejoin="round"
        aria-hidden="true"
      >
        <path :d="state === 'copied' ? 'M5 12.5l4.5 4.5L19 7.5' : 'M9 9h10.5v10.5H9zM5 15V4.5h10.5'" />
      </svg>
    </button>
    <span role="status" class="sr-only">{{
      state === "copied" ? `${what} copied.` : state === "failed" ? "Copy failed" : ""
    }}</span>
  </span>
  <span v-else class="inline-flex flex-wrap items-center" :class="shown ? 'gap-2' : 'gap-3'">
    <button
      v-if="shown"
      type="button"
      class="s-copy"
      :aria-label="`Copy ${what} ${shown}`"
      :title="value"
      @click="copy"
    >
      <span class="s-copy-text">{{ shown }}</span>
      <svg
        width="16"
        height="16"
        viewBox="0 0 24 24"
        fill="none"
        stroke="currentColor"
        stroke-width="2"
        stroke-linecap="round"
        stroke-linejoin="round"
        aria-hidden="true"
        class="flex-none"
      >
        <path :d="state === 'copied' ? 'M5 12.5l4.5 4.5L19 7.5' : 'M9 9h10.5v10.5H9zM5 15V4.5h10.5'" />
      </svg>
    </button>
    <button v-else type="button" class="s-btn" :class="{ 's-btn-primary': primary }" @click="copy">
      <svg
        width="16"
        height="16"
        viewBox="0 0 24 24"
        fill="none"
        stroke="currentColor"
        stroke-width="2"
        stroke-linecap="round"
        stroke-linejoin="round"
        aria-hidden="true"
      >
        <path :d="state === 'copied' ? 'M5 12.5l4.5 4.5L19 7.5' : 'M8 8h11v11H8zM5 16H4V5h11v1'" />
      </svg>
      <span
        >{{ state === "copied" ? "Copied" : "Copy" }}<span class="sr-only"> {{ what }}</span></span
      >
    </button>
    <span role="status" class="s-muted"
      >{{ state === "failed" ? "Copy failed" : ""
      }}<span class="sr-only">{{ state === "copied" ? `${what} copied.` : "" }}</span></span
    >
  </span>
</template>

<script setup lang="ts">
import { onBeforeUnmount, ref } from "vue";

const props = withDefaults(
  defineProps<{ value: string; what?: string; primary?: boolean; shown?: string; icon?: boolean }>(),
  {
    what: "address",
    primary: false,
    shown: "",
    icon: false,
  },
);

const state = ref<"" | "copied" | "failed">("");
let timer: ReturnType<typeof setTimeout> | undefined;

// Never disabled while it reports: copying again is harmless, and a failure must be retryable.
async function copy() {
  clearTimeout(timer);
  state.value = "";
  try {
    await navigator.clipboard.writeText(props.value);
    state.value = "copied";
  } catch {
    state.value = "failed";
  }
  timer = setTimeout(() => {
    state.value = "";
  }, 2000);
}

onBeforeUnmount(() => clearTimeout(timer));
</script>
