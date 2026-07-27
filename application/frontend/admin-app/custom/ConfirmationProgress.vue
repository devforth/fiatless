<template>
  <div class="min-w-40">
    <div class="flex flex-wrap items-center gap-2">
      <span class="font-medium text-gray-900 dark:text-gray-100">
        {{ progress.headline }}
      </span>
      <span
        v-if="progress.percent"
        class="rounded bg-gray-100 px-1.5 py-0.5 text-xs text-gray-700 dark:bg-gray-800 dark:text-gray-200"
      >
        {{ progress.percent }}
      </span>
      <span
        v-if="progress.stale"
        class="rounded border border-red-300 bg-red-100 px-1.5 py-0.5 text-xs font-semibold text-red-800 dark:border-red-700 dark:bg-red-900 dark:text-red-100"
        aria-label="Scanner stale; confirmation progress is frozen"
      >
        Stale
      </span>
    </div>
    <div v-if="progress.remaining" class="mt-1 text-xs text-gray-500 dark:text-gray-400">
      {{ progress.remaining }}
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type {
  AdminForthResourceColumnCommon,
  AdminForthResourceCommon,
  AdminUser,
} from "@/types/Common";

import { formatConfirmationProgress } from "./confirmationProgress";

const props = defineProps<{
  column: AdminForthResourceColumnCommon;
  record: Record<string, unknown>;
  meta?: unknown;
  resource: AdminForthResourceCommon;
  adminUser?: AdminUser;
}>();

const progress = computed(() => formatConfirmationProgress(props.record));
</script>
