<template>
  <div class="space-y-3">
    <dl v-if="sources.length" class="grid gap-x-6 gap-y-2 text-sm leading-6 text-consoleText sm:grid-cols-[9rem_minmax(0,1fr)]">
      <template v-for="[provider, instrument] in sources" :key="provider">
        <dt class="text-consoleTextDim">{{ providerName(provider) }}</dt>
        <dd class="console-figure break-all">{{ instrument }}</dd>
      </template>
    </dl>
    <p v-else class="text-sm text-consoleTextDim">No price sources. With no USD price, every payout of this coin waits for approval under Auto within limits.</p>
    <p v-if="notice" role="status" class="s-good m-0">{{ notice }}</p>
    <button v-if="mayEdit && !editing" type="button" class="s-btn" @click="open">Edit price sources</button>
    <!-- Only the price sources change here; the coin's code, name and deployments stay as they are. -->
    <form v-if="editing" class="max-w-xl space-y-3" @submit.prevent="save">
      <RateSources :value="{ rate_sources: mapping }" @update:value="draft = $event.rate_sources" />
      <label class="block">
        <span class="mb-1 block text-xs font-medium text-consoleText">Reason</span>
        <input v-model="reason" class="s-field" type="text" maxlength="200" autocomplete="off" placeholder="Audit only, e.g. Kraken renamed its pair" />
      </label>
      <p v-if="error" role="alert" class="s-bad m-0">{{ error }}</p>
      <span class="flex flex-wrap gap-2">
        <button type="button" class="s-btn" :disabled="busy" @click="editing = false">Cancel</button>
        <button type="submit" class="s-btn s-btn-primary" :disabled="busy || !reason.trim()">{{ busy ? "Saving…" : "Save" }}</button>
      </span>
    </form>
  </div>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import { useCoreStore } from "@/stores/core";
import RateSources from "./RateSources.vue";
import { can } from "./can";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { RATE_PROVIDERS, inputsFromRateSources, rateSourcesFromInputs } from "./rateSources";
import { errorMessageOf } from "./withdrawalForm";

const props = defineProps<{ record: Record<string, unknown> }>();
const core = useCoreStore();
// The route and the backend hold the same key; this only decides rendering.
const mayEdit = computed(() => can(core.adminUser, "custom:coins.price_sources"));

// Every text instrument stored, a provider the collector no longer asks included.
const storedOf = (value: unknown): Record<string, string> => {
  const sources = value !== null && typeof value === "object" && "rate_sources" in value ? value.rate_sources : null;
  return sources !== null && typeof sources === "object" && !Array.isArray(sources)
    ? Object.fromEntries(Object.entries(sources).filter((entry): entry is [string, string] => typeof entry[1] === "string"))
    : {};
};
// What the backend last confirmed: the page's record until a save answers with the new mapping.
const saved = ref<Record<string, string> | null>(null);
const mapping = computed(() => saved.value ?? storedOf(props.record.meta));
const sources = computed(() => Object.entries(mapping.value).sort(([a], [b]) => a.localeCompare(b)));
const providerName = (name: string) => RATE_PROVIDERS.find(provider => provider.name === name)?.label.split(" — ")[0] ?? name;

const editing = ref(false);
const busy = ref(false);
const draft = ref<Record<string, string>>({});
const reason = ref("");
const error = ref("");
const notice = ref("");

function open() {
  // Only the providers the form offers: a retired one is not sent, so saving drops it.
  draft.value = rateSourcesFromInputs(inputsFromRateSources({ rate_sources: mapping.value })).rate_sources;
  reason.value = error.value = notice.value = "";
  editing.value = true;
}

async function save() {
  if (busy.value) return;
  busy.value = true;
  error.value = "";
  try {
    const response = await fetch(`${CONSOLE_BASE_URL}/api/coins/${encodeURIComponent(String(props.record.id))}/rate-sources`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ rate_sources: draft.value, reason: reason.value.trim() }),
      cache: "no-store",
    });
    const answer: unknown = await response.json().catch(() => null);
    if (!response.ok) throw new Error(errorMessageOf(answer, response.status));
    saved.value = storedOf(answer);
    editing.value = false;
    notice.value = "Price sources saved. The next price poll asks for them.";
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : "The backend did not accept the change.";
  } finally {
    busy.value = false;
  }
}
</script>
