<template>
  <!-- A 44px copy target; the status beside it is the live region, outside the button so it is announced. -->
  <span class="inline-flex flex-wrap items-center gap-3">
    <button type="button" class="s-btn" :class="{ 's-btn-primary': primary }" @click="copy">
      <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path :d="state === 'copied' ? 'M5 12.5l4.5 4.5L19 7.5' : 'M8 8h11v11H8zM5 16H4V5h11v1'" /></svg>
      <span>{{ state === 'copied' ? 'Copied' : 'Copy' }}<span class="sr-only"> {{ what }}</span></span>
    </button>
    <span role="status" class="s-muted">{{ state === 'failed' ? 'Copy failed' : '' }}<span class="sr-only">{{ state === 'copied' ? `${what} copied.` : '' }}</span></span>
  </span>
</template>

<script setup lang="ts">
import { onBeforeUnmount, ref } from "vue";

const props = withDefaults(defineProps<{ value: string; what?: string; primary?: boolean }>(), { what: "address", primary: false });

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
  timer = setTimeout(() => { state.value = ""; }, 2000);
}

onBeforeUnmount(() => clearTimeout(timer));
</script>
