<template>
  <!-- The lists' filters: each one set is a pill that removes it, what a link set first; the rest are the usual controls. -->
  <div role="group" aria-label="Filters" class="ledger-bar">
    <span v-for="pill in pills" :key="pill.key" class="ledger-pill">
      <span class="truncate">{{ pill.text }}</span>
      <button
        type="button"
        class="ledger-pill-off"
        :aria-label="`Remove the ${pill.what} filter`"
        @click="emit('update:modelValue', dropPill(modelValue, pill.key))"
      >
        <svg
          width="16"
          height="16"
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          stroke-width="2"
          stroke-linecap="round"
          aria-hidden="true"
        >
          <path d="M6 6l12 12M18 6L6 18" />
        </svg>
      </button>
    </span>
    <template v-if="modelValue.status === 'all'">
      <label :for="`${kind}-status`" class="sr-only">Status</label>
      <select :id="`${kind}-status`" class="ledger-pick" value="all" @change="pick({ status: valueOf($event) })">
        <option v-for="tab in STATUS_TABS[kind]" :key="tab.id" :value="tab.id">
          {{ tab.id === "all" ? "All statuses" : tab.label }}
        </option>
      </select>
    </template>
    <template v-if="networks.length && modelValue.network === 'all'">
      <label :for="`${kind}-net`" class="sr-only">Network</label>
      <select :id="`${kind}-net`" class="ledger-pick" value="all" @change="pick({ network: valueOf($event) })">
        <option value="all">All networks</option>
        <option v-for="network in networks" :key="network.id" :value="network.id">{{ network.label }}</option>
      </select>
    </template>
    <template v-if="assets.length && modelValue.asset === 'all' && !modelValue.scope.chain_asset_id">
      <label :for="`${kind}-asset`" class="sr-only">Asset</label>
      <select :id="`${kind}-asset`" class="ledger-pick" value="all" @change="pick({ asset: valueOf($event) })">
        <option value="all">All assets</option>
        <option v-for="asset in assets" :key="asset" :value="asset">{{ asset }}</option>
      </select>
    </template>
    <template v-if="modelValue.when === 'any' || customOpen">
      <label :for="`${kind}-when`" class="sr-only">Time</label>
      <select :id="`${kind}-when`" class="ledger-pick" :value="modelValue.when" @change="pickWhen">
        <option v-for="option in WHEN_OPTIONS" :key="option.id" :value="option.id">{{ option.label }}</option>
      </select>
    </template>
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
    <button v-if="active" type="button" class="s-link ledger-clear" @click="clear">Clear</button>
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from "vue";
import {
  DEFAULT_QUERY,
  STATUS_TABS,
  WHEN_OPTIONS,
  dropPill,
  pillsOf,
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
    /** Each asset's symbol by its id, for an exact asset's pill. */
    assetNames?: Record<string, string>;
    /** Each customer by a deposit address of theirs, as the payments read name them. */
    customerNames?: Record<string, string>;
  }>(),
  { searchIcon: false, networks: () => [], assets: () => [], assetNames: () => ({}), customerNames: () => ({}) },
);
const emit = defineEmits<{ (e: "update:modelValue", value: LedgerQuery): void }>();

const valueOf = (event: Event) => (event.target as HTMLInputElement | HTMLSelectElement).value;
// A new filter starts at the first page.
const pick = (patch: Partial<LedgerQuery>) => emit("update:modelValue", { ...props.modelValue, ...patch, page: 0 });
const pickWhen = (event: Event) => pick({ when: valueOf(event) as When, from: "", to: "" });

const pills = computed(() =>
  pillsOf(props.kind, props.modelValue, {
    network: (id) => props.networks.find((network) => network.id === id)?.label ?? "",
    asset: (id) => props.assetNames[id] ?? "",
    customer: (id) => props.customerNames[id] ?? "",
  }),
);
// Custom with no day yet keeps its select, to pick another; a day set shows as the time pill.
const customOpen = computed(() => props.modelValue.when === "custom" && !props.modelValue.from && !props.modelValue.to);
const active = computed(() => pills.value.length > 0 || props.modelValue.q.trim() !== "" || customOpen.value);
function clear() {
  text.value = "";
  emit("update:modelValue", {
    ...DEFAULT_QUERY,
    scope: {},
    sort: props.modelValue.sort,
  });
}

// The search goes out once typing pauses.
const text = ref(props.modelValue.q);
let typing: ReturnType<typeof setTimeout> | undefined;
watch(text, (value) => {
  clearTimeout(typing);
  typing = setTimeout(() => {
    if (value !== props.modelValue.q) pick(searchPatch(props.kind, value, props.modelValue.scope));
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
