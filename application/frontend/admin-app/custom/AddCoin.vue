<template>
  <Dialog class="w-[600px]" header="New coin" :buttons="buttons">
    <template #trigger>
      <Button @click="reset" icon="flowbite:plus-solid">New coin</Button>
    </template>

    <div class="space-y-3 p-4 text-sm">
      <p class="text-xs text-gray-600 dark:text-gray-400">
        The code is the coin's stable identity (lowercase letters, digits, "-" or "_") and cannot be changed
        later. The row is written by the backend and recorded against your name in the audit trail first.
      </p>
      <label class="block">
        <span class="mb-1 block font-medium">Code</span>
        <Input type="text" fullWidth v-model="form.code" placeholder="usdt" />
      </label>
      <label class="block">
        <span class="mb-1 block font-medium">Name</span>
        <Input type="text" fullWidth v-model="form.name" placeholder="USD Tether" />
      </label>
      <label class="block">
        <span class="mb-1 block font-medium">Symbol</span>
        <Input type="text" fullWidth v-model="form.symbol" placeholder="USDT" />
      </label>
      <label class="block">
        <span class="mb-1 block font-medium">Logo (optional)</span>
        <Input type="text" fullWidth v-model="form.logo_url" placeholder="/static/usdt.svg" />
        <span class="text-xs text-gray-500 dark:text-gray-400">A file the backend serves from /static/, or blank.</span>
      </label>
      <label class="flex items-center gap-2">
        <input type="checkbox" v-model="form.is_active" />
        <span>Active</span>
      </label>

      <fieldset class="space-y-2 border-t border-gray-200 pt-3 dark:border-gray-700">
        <legend class="font-medium">Rate sources (optional)</legend>
        <p class="text-xs text-gray-500 dark:text-gray-400">
          One instrument per provider, in the shape that provider fetches. Leave a provider blank to skip it.
        </p>
        <label v-for="provider in PROVIDERS" :key="provider.name" class="block">
          <span class="mb-1 block text-xs font-medium">{{ provider.label }}</span>
          <Input type="text" fullWidth v-model="sources[provider.name]" :placeholder="provider.example" />
        </label>
      </fieldset>

      <p v-if="error" role="alert" class="rounded border border-red-300 p-3 text-red-700 dark:text-red-300">
        {{ error }}
      </p>
    </div>
  </Dialog>
</template>

<script setup lang="ts">
import { computed, reactive, ref } from "vue";
import { Button, Dialog, Input } from "@/afcl";

defineProps<{ meta?: unknown; resource?: unknown }>();

// Labelled with the shape each adapter enforces (internal/rates/providers.go),
// so an operator can see why a mapping was refused before the backend says so.
const PROVIDERS = [
  { name: "kraken", label: "Kraken — uppercase pair ending in USD", example: "XXBTZUSD" },
  { name: "bitfinex", label: "Bitfinex — t + symbol + USD", example: "tBTCUSD" },
  { name: "bitstamp", label: "Bitstamp — lowercase pair", example: "btcusd" },
  { name: "gemini", label: "Gemini — lowercase pair", example: "btcusd" },
  { name: "coinranking", label: "Coinranking — coin uuid", example: "Qwsogvtv82FCd" },
] as const;

const form = reactive({ code: "", name: "", symbol: "", logo_url: "", is_active: true });
const sources = reactive<Record<string, string>>({ kraken: "", bitfinex: "", bitstamp: "", gemini: "", coinranking: "" });
const error = ref("");
const busy = ref(false);

const complete = computed(
  () => form.code.trim() !== "" && form.name.trim() !== "" && form.symbol.trim() !== "",
);

const buttons = computed(() => [
  {
    label: "Create",
    options: { disabled: busy.value || !complete.value },
    onclick: (dialog: { hide: () => void }) => { void create(dialog); },
  },
  {
    label: "Cancel",
    options: { variant: "secondary" },
    onclick: (dialog: { hide: () => void }) => dialog.hide(),
  },
]);

function reset() {
  error.value = "";
}

// Nothing is applied optimistically: the dialog stays open on a refusal and
// shows the backend's words; the list reloads only once the row exists.
async function create(dialog: { hide: () => void }) {
  if (busy.value || !complete.value) return;
  busy.value = true;
  error.value = "";
  const rate_sources: Record<string, string> = {};
  for (const provider of PROVIDERS) {
    const instrument = sources[provider.name].trim();
    if (instrument !== "") rate_sources[provider.name] = instrument;
  }
  const payload = {
    code: form.code.trim().toLowerCase(),
    name: form.name.trim(),
    symbol: form.symbol.trim(),
    logo_url: form.logo_url.trim(),
    is_active: form.is_active,
    rate_sources,
  };
  try {
    const response = await fetch("/admin/api/coins", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
      signal: AbortSignal.timeout(15000),
    });
    const body: unknown = await response.json().catch(() => null);
    if (!response.ok) {
      const stated = (body as { error?: unknown } | null)?.error;
      throw new Error(
        typeof stated === "string" && stated !== "" ? stated : `Could not create the coin (${response.status}).`,
      );
    }
    dialog.hide();
    window.location.reload();
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : "The coin could not be sent.";
  } finally {
    busy.value = false;
  }
}
</script>
