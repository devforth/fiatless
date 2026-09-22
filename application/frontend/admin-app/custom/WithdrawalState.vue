<template>
  <div class="min-w-0">
    <span
      class="inline-flex h-[22px] items-center gap-1.5 whitespace-nowrap rounded-full border px-[9px] text-xs font-semibold"
      :class="view.pill"
    >
      <span class="h-[5px] w-[5px] shrink-0 rounded-full" :class="view.dot" aria-hidden="true"></span>
      {{ view.label }}
    </span>
    <p
      v-if="view.reason"
      class="mt-1 max-w-[260px] truncate text-xs"
      :class="view.tone === 'negative' ? 'text-consoleNegative' : 'text-consoleTextDim'"
      :title="view.why || view.reason"
    >{{ view.reason }}</p>
  </div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { withdrawalView } from "./withdrawalState";

// Also a list cell: AdminForth passes column, resource and meta too, declared so they do not land on the root as attributes.
const props = defineProps<{ record: Record<string, unknown>; column?: unknown; resource?: unknown; meta?: unknown; adminUser?: unknown }>();
const view = computed(() => withdrawalView(props.record));
</script>
