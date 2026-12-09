<template>
  <!-- The S segmented control for filters and tabs: pressed segments say so with aria-pressed. -->
  <div role="group" :aria-label="label" class="s-seg-track">
    <button
      v-for="option in options"
      :key="option.id"
      type="button"
      class="s-seg"
      :aria-pressed="option.id === modelValue ? 'true' : 'false'"
      @click="emit('update:modelValue', option.id)"
    >
      <ChainDot v-if="option.chain" :chain="option.chain" small />
      <span class="min-w-0">{{ option.label }}</span>
    </button>
  </div>
</template>

<script setup lang="ts">
import ChainDot from "./ChainDot.vue";

defineProps<{ label: string; options: { id: string; label: string; chain?: string }[]; modelValue: string }>();
const emit = defineEmits<{ (e: "update:modelValue", value: string): void }>();
</script>
