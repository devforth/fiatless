<template>
  <details class="evidence group rounded-md border border-consoleLine bg-consoleSurface text-consoleText" :open="open">
    <summary class="flex cursor-pointer list-none items-center gap-2 px-4 py-2.5 text-sm font-medium text-consoleTextDim hover:text-consoleText">
      <span aria-hidden="true" class="inline-block text-xs group-open:rotate-90 motion-safe:transition-transform">▸</span>{{ title }}
    </summary>
    <div class="border-t border-consoleLine px-4 py-3 text-[13px]"><slot /></div>
  </details>
</template>

<script setup lang="ts">
withDefaults(defineProps<{ title?: string; open?: boolean }>(), { title: "Chain evidence", open: false });
</script>

<style scoped>
.evidence summary::-webkit-details-marker { display: none; }
</style>
