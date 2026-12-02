<template>
  <div class="w-full space-y-2">
    <p class="text-xs text-consoleTextDim">Optional. Leave a provider blank to skip it.</p>
    <label v-for="provider in RATE_PROVIDERS" :key="provider.name" class="block">
      <span class="mb-1 block text-xs font-medium text-consoleText">{{ provider.label }}</span>
      <Input type="text" fullWidth v-model="inputs[provider.name]" :placeholder="provider.example" />
    </label>
  </div>
</template>

<script setup lang="ts">
import { reactive, watch } from "vue";
import { Input } from "@/afcl";
import { RATE_PROVIDERS, inputsFromRateSources, rateSourcesFromInputs } from "./rateSources";

// What this emits becomes record.meta, which coins.ts's beforeSave hook sends to the backend as rate_sources; the coin
// page's edit form passes the stored mapping as value and sends what this emits to the price-source door.
const props = defineProps<{
  column?: unknown;
  value?: unknown;
  record?: unknown;
  meta?: unknown;
  resource?: unknown;
  adminUser?: unknown;
  readonly?: boolean;
}>();
const emit = defineEmits<{
  (e: "update:value", value: { rate_sources: Record<string, string> }): void;
}>();

const inputs = reactive<Record<string, string>>(inputsFromRateSources(props.value));
watch(inputs, () => emit("update:value", rateSourcesFromInputs(inputs)));
</script>
