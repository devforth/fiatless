<template>
  <span
    class="console-figure text-[13px]"
    :class="attempts.exhausted ? 'text-consoleNegative' : 'text-consoleTextDim'"
    :title="attempts.exhausted ? 'Every retry was used.' : undefined"
  >{{ attempts.text }}</span>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type {
  AdminForthResourceColumnCommon,
  AdminForthResourceCommon,
  AdminUser,
} from "@/types/Common";

import { attemptsView } from "./withdrawalState";

// "3 / 10" rather than a bare 3. The count alone says nothing without its
// ceiling, and the ceiling is per withdrawal.
const props = defineProps<{
  column: AdminForthResourceColumnCommon;
  record: Record<string, unknown>;
  meta?: unknown;
  resource: AdminForthResourceCommon;
  adminUser?: AdminUser;
}>();

const attempts = computed(() => attemptsView(props.record));
</script>
