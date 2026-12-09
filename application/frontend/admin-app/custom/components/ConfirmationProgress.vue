<template>
  <div class="min-w-40">
    <div class="flex flex-wrap items-center gap-2">
      <span class="font-medium text-consoleText">
        {{ progress.headline }}
      </span>
      <span
        v-if="progress.percent"
        class="rounded bg-consoleRaised px-1.5 py-0.5 text-xs text-consoleTextDim text-consoleText"
      >
        {{ progress.percent }}
      </span>
      <span
        v-if="progress.stale"
        class="rounded border border-pillNegativeEdge bg-pillNegativeFill px-1.5 py-0.5 text-xs font-semibold text-consoleNegative"
        aria-label="Scanner stale; confirmation progress is frozen"
      >
        Stale
      </span>
    </div>
    <div v-if="progress.remaining" class="mt-1 text-xs text-consoleTextDim">
      {{ progress.remaining }}
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type { AdminForthResourceColumnCommon, AdminForthResourceCommon, AdminUser } from "@/types/Common";

import { formatConfirmationProgress } from "../shared/confirmationProgress";

const props = defineProps<{
  column: AdminForthResourceColumnCommon;
  record: Record<string, unknown>;
  meta?: unknown;
  resource: AdminForthResourceCommon;
  adminUser?: AdminUser;
}>();

const progress = computed(() => formatConfirmationProgress(props.record));
</script>
