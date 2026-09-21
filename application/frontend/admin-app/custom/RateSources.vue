<template>
  <div class="w-full space-y-2">
    <p class="text-xs text-consoleTextDim">
      One instrument per provider, in the exact shape that provider fetches; leave a provider blank to skip it.
      The backend refuses a shape it cannot fetch and names the provider.
    </p>
    <label v-for="provider in RATE_PROVIDERS" :key="provider.name" class="block">
      <span class="mb-1 block text-xs font-medium text-consoleText">{{ provider.label }}</span>
      <Input type="text" fullWidth v-model="inputs[provider.name]" :placeholder="provider.example" />
    </label>
  </div>
</template>

<script setup lang="ts">
import { reactive, watch } from "vue";
import { Input } from "@/afcl";
import { RATE_PROVIDERS, rateSourcesFromInputs } from "./rateSources";

// The create-page column component contract (ColumnValueInput.vue): the value
// this emits becomes record.meta, which the resource's beforeSave hook sends
// to the backend as rate_sources.
defineProps<{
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

const inputs = reactive<Record<string, string>>(
  Object.fromEntries(RATE_PROVIDERS.map((provider) => [provider.name, ""])),
);
watch(inputs, () => emit("update:value", rateSourcesFromInputs(inputs)));
</script>
