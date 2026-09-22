<template>
  <span class="font-mono" :class="attempts.exhausted ? 'text-consoleNegative' : ''" :title="attempts.exhausted ? 'Every retry was used.' : undefined">{{ attempts.text }}</span>
  <span v-if="next" class="text-consoleTextDim"> · next {{ next }}</span>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { formatConsoleDateTime } from "./consoleDate";
import { attemptsView } from "./withdrawalState";

const props = defineProps<{ record: Record<string, unknown> }>();
const attempts = computed(() => attemptsView(props.record));
const next = computed(() => formatConsoleDateTime(props.record.next_attempt_at));
</script>
