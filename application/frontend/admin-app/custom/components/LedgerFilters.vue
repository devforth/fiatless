<template>
  <!-- The Payments and Transactions filters: one search, the status segments, network, asset and time. -->
  <div role="group" aria-label="Filters" class="ledger-bar">
    <span class="ledger-search" :class="{ 'ledger-search-icon': searchIcon }">
      <svg
        v-if="searchIcon"
        width="16"
        height="16"
        viewBox="0 0 24 24"
        fill="none"
        stroke="currentColor"
        stroke-width="2"
        stroke-linecap="round"
        stroke-linejoin="round"
        aria-hidden="true"
      >
        <path d="M11 18a7 7 0 1 0 0-14 7 7 0 0 0 0 14zM20 20l-4-4" />
      </svg>
      <label :for="`${kind}-q`" class="sr-only">{{ searchLabel }}</label>
      <input
        :id="`${kind}-q`"
        v-model="text"
        type="search"
        class="s-field"
        :placeholder="searchLabel"
        autocomplete="off"
        spellcheck="false"
      />
    </span>
    <Segmented
      label="Status"
      :options="STATUS_TABS[kind]"
      :model-value="modelValue.status"
      @update:model-value="(status) => pick({ status })"
    />
    <template v-if="networks.length">
      <label :for="`${kind}-net`" class="sr-only">Network</label>
      <select
        :id="`${kind}-net`"
        class="ledger-pick"
        :value="modelValue.network"
        @change="pick({ network: valueOf($event) })"
      >
        <option value="all">All networks</option>
        <option v-for="network in networks" :key="network.id" :value="network.id">{{ network.label }}</option>
      </select>
    </template>
    <template v-if="assets.length">
      <label :for="`${kind}-asset`" class="sr-only">Asset</label>
      <select
        :id="`${kind}-asset`"
        class="ledger-pick"
        :value="modelValue.asset"
        @change="pick({ asset: valueOf($event) })"
      >
        <option value="all">All assets</option>
        <option v-for="asset in assets" :key="asset" :value="asset">{{ asset }}</option>
      </select>
    </template>
    <label :for="`${kind}-when`" class="sr-only">Time</label>
    <select :id="`${kind}-when`" class="ledger-pick" :value="modelValue.when" @change="pickWhen">
      <option v-for="option in WHEN_OPTIONS" :key="option.id" :value="option.id">{{ option.label }}</option>
    </select>
    <span v-if="modelValue.when === 'custom'" class="ledger-days">
      <label :for="`${kind}-from`" class="sr-only">From</label>
      <input
        :id="`${kind}-from`"
        type="date"
        class="ledger-day"
        :value="modelValue.from"
        @change="pick({ from: valueOf($event) })"
      />
      <span aria-hidden="true" class="s-muted">to</span>
      <label :for="`${kind}-to`" class="sr-only">To</label>
      <input
        :id="`${kind}-to`"
        type="date"
        class="ledger-day"
        :value="modelValue.to"
        @change="pick({ to: valueOf($event) })"
      />
    </span>
    <button v-if="active" type="button" class="s-link ledger-clear" @click="clear">Clear</button>
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from "vue";
import Segmented from "./Segmented.vue";
import {
  DEFAULT_QUERY,
  STATUS_TABS,
  WHEN_OPTIONS,
  searchPatch,
  type LedgerKind,
  type LedgerQuery,
  type When,
} from "../lib/ledgerQuery";

const props = withDefaults(
  defineProps<{
    kind: LedgerKind;
    modelValue: LedgerQuery;
    searchLabel: string;
    searchIcon?: boolean;
    networks?: { id: string; label: string }[];
    assets?: string[];
  }>(),
  { searchIcon: false, networks: () => [], assets: () => [] },
);
const emit = defineEmits<{ (e: "update:modelValue", value: LedgerQuery): void }>();

const valueOf = (event: Event) => (event.target as HTMLInputElement | HTMLSelectElement).value;
// A new filter starts at the first page.
const pick = (patch: Partial<LedgerQuery>) => emit("update:modelValue", { ...props.modelValue, ...patch, page: 0 });
const pickWhen = (event: Event) => pick({ when: valueOf(event) as When });

const active = computed(() => {
  const query = props.modelValue;
  return (
    query.q.trim() !== "" ||
    query.status !== "all" ||
    query.network !== "all" ||
    query.asset !== "all" ||
    query.when !== "any" ||
    Object.keys(query.scope).length > 0
  );
});
function clear() {
  text.value = "";
  emit("update:modelValue", { ...DEFAULT_QUERY, scope: {}, sort: props.modelValue.sort });
}

// The search goes out once typing pauses.
const text = ref(props.modelValue.q);
let typing: ReturnType<typeof setTimeout> | undefined;
watch(text, (value) => {
  clearTimeout(typing);
  typing = setTimeout(() => {
    if (value !== props.modelValue.q) pick(searchPatch(props.kind, value));
  }, 300);
});
watch(
  () => props.modelValue.q,
  (value) => {
    if (value !== text.value) text.value = value;
  },
);
onBeforeUnmount(() => clearTimeout(typing));
</script>
