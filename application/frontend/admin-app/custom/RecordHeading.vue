<template>
  <header v-if="record && resource" ref="heading" class="console-record-heading">
    <p>{{ resource.label }}</p>
    <h1>{{ record._label || 'Record details' }}</h1>
  </header>
</template>

<script setup lang="ts">
import { onMounted, ref } from 'vue';

defineProps<{
  resource?: { label: string } | null;
  record?: Record<string, unknown> | null;
}>();

const heading = ref<HTMLElement | null>(null);
onMounted(() => {
  // AdminForth's section titles are plain divs; expose their visual hierarchy
  // to heading navigation without replacing its permission-aware renderer.
  heading.value?.parentElement?.querySelectorAll(
    ':scope > .flex.flex-col.gap-4 > div > .font-semibold',
  ).forEach((title) => {
    title.setAttribute('role', 'heading');
    title.setAttribute('aria-level', '2');
  });
});
</script>
