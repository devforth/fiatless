<template>
  <!-- The record's name is the page's h1, in the top bar; the empty header keeps the record layout's anchor. -->
  <header v-if="record && resource" ref="heading" class="console-record-heading">
    <!-- Keyed by ready: a Teleport resolves its target once, so one mounted before the bar must mount again. -->
    <Teleport :key="`title-${ready}`" defer :to="`#${TOP_TITLE_ID}`" :disabled="!ready">
      <h1 class="console-title">{{ record._label || "Record details" }}</h1>
    </Teleport>
  </header>
</template>

<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref, watch } from "vue";
import { TOP_TITLE_ID, claimTitle, onTopBar, topBarReady } from "../lib/topBar";

const props = defineProps<{
  resource?: { label: string } | null;
  record?: Record<string, unknown> | null;
}>();

const ready = ref(topBarReady());
const off = onTopBar(() => {
  ready.value = topBarReady();
});
// The title is claimed only while this heading renders one.
let release: (() => void) | null = null;
watch(
  () => Boolean(props.record && props.resource),
  (shown) => {
    if (shown && !release) release = claimTitle();
    if (!shown && release) {
      release();
      release = null;
    }
  },
  { immediate: true },
);

const heading = ref<HTMLElement | null>(null);
onMounted(() => {
  // AdminForth's section titles are plain divs; give them heading semantics without replacing its permission-aware renderer.
  heading.value?.parentElement
    ?.querySelectorAll(":scope > .flex.flex-col.gap-4 > div > .font-semibold")
    .forEach((title) => {
      title.setAttribute("role", "heading");
      title.setAttribute("aria-level", "2");
    });
});
onBeforeUnmount(() => {
  off();
  release?.();
});
</script>
