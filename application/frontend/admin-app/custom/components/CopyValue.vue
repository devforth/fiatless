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
      <Icon :name="state === 'copied' ? 'check' : 'copy'" />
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
      <Icon :name="state === 'copied' ? 'check' : 'copy'" class="flex-none" />
    </button>
    <button v-else type="button" class="s-btn" :class="{ 's-btn-primary': primary }" @click="copy">
      <Icon :name="state === 'copied' ? 'check' : 'copyLarge'" />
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
import Icon from "./Icon.vue";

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
