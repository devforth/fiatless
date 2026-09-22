<template>
  <header class="mb-4 flex flex-wrap items-start justify-between gap-4 text-consoleText">
    <div class="min-w-0">
      <h1 class="text-[20px] font-semibold tracking-[-0.01em]">{{ title }}</h1>
      <p v-if="subtitle" class="mt-1 text-sm text-consoleTextDim">{{ subtitle }}</p>
    </div>
    <div v-if="$slots.actions" class="flex flex-wrap items-center gap-2 text-sm"><slot name="actions" /></div>
  </header>
</template>

<script setup lang="ts">
defineProps<{ title: string; subtitle?: string }>();
</script>
