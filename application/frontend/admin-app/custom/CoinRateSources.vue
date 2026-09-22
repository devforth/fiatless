<template>
  <dl v-if="sources.length" class="grid gap-x-6 gap-y-2 text-sm leading-6 text-consoleText sm:grid-cols-[9rem_minmax(0,1fr)]">
    <template v-for="[provider, instrument] in sources" :key="provider">
      <dt class="text-consoleTextDim">{{ providerName(provider) }}</dt>
      <dd class="console-figure break-all">{{ instrument }}</dd>
    </template>
  </dl>
  <p v-else class="text-sm text-consoleTextDim">No price sources.</p>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { RATE_PROVIDERS } from "./rateSources";

const props = defineProps<{ record: Record<string, unknown> }>();
const sources = computed(() => {
  const meta = props.record.meta;
  const mappings = meta && typeof meta === "object" && "rate_sources" in meta ? meta.rate_sources : null;
  return mappings && typeof mappings === "object" && !Array.isArray(mappings)
    ? Object.entries(mappings).filter((entry): entry is [string, string] => typeof entry[1] === "string").sort(([a], [b]) => a.localeCompare(b))
    : [];
});
const providerName = (name: string) => RATE_PROVIDERS.find(provider => provider.name === name)?.label.split(" — ")[0] ?? name;
</script>
