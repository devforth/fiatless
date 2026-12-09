<template>
  <!-- The name and the page's buttons belong in the top bar; until the bar is mounted they render here. Keyed by
       ready: a Teleport resolves its target once, so one mounted before the bar must mount again to move there. -->
  <Teleport :key="`title-${ready}`" defer :to="`#${TOP_TITLE_ID}`" :disabled="!ready">
    <h1 class="console-title">
      <span v-if="kind" class="sr-only">{{ kind }} </span>{{ title }}
    </h1>
  </Teleport>
  <Teleport v-if="$slots.actions" :key="`actions-${ready}`" defer :to="`#${TOP_ACTIONS_ID}`" :disabled="!ready">
    <div class="console-page-actions"><slot name="actions" /></div>
  </Teleport>
  <p v-if="subtitle" class="mb-4 text-sm text-consoleTextDim">{{ subtitle }}</p>
</template>

<script setup lang="ts">
import { onBeforeUnmount, ref } from "vue";
import { TOP_ACTIONS_ID, TOP_TITLE_ID, claimTitle, onTopBar, topBarReady } from "../lib/topBar";

// kind: what the title names, for a screen reader only ("Payout" before a payout's reference).
defineProps<{ title: string; subtitle?: string; kind?: string }>();

const ready = ref(topBarReady());
const off = onTopBar(() => {
  ready.value = topBarReady();
});
const release = claimTitle();
onBeforeUnmount(() => {
  off();
  release();
});
</script>
