<template>
  <Evidence title="Details" class="mt-6">
    <dl class="grid grid-cols-[max-content_minmax(0,1fr)] gap-x-6 gap-y-1.5">
      <template v-for="[label, value] in rows" :key="label">
        <dt class="text-consoleTextDim">{{ label }}</dt>
        <dd class="break-words">{{ value }}</dd>
      </template>
    </dl>
  </Evidence>
</template>

<script setup lang="ts">
import { computed } from "vue";
import Evidence from "./Evidence.vue";
import { customerDetails } from "./walletListState";

const props = defineProps<{ record: Record<string, unknown>; resource?: unknown; adminUser?: unknown; meta?: unknown }>();
const rows = computed(() => customerDetails(props.record ?? {}));
</script>
