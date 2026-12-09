<template>
  <!-- A Bitcoin transaction's inputs and outputs, as the node reads them: two lists and their totals, in BTC or sat, joined
       by ribbons where the card is wide enough. Its own card on the on-chain record page; bare inside a transaction page's Evidence. -->
  <section
    v-if="showPanel"
    aria-labelledby="bitcoin-flow-title"
    class="ledger-flow"
    :class="{ 's-card ledger-flow-card': !bare }"
    :aria-busy="loading ? 'true' : 'false'"
  >
    <div class="ledger-flow-bar">
      <h3 id="bitcoin-flow-title" :class="bare ? 'sr-only' : 'ledger-flow-title'">Inputs and outputs</h3>
      <Segmented
        v-if="available && sides.some((side) => side.visible)"
        label="Unit"
        :options="UNITS"
        :model-value="unit"
        @update:model-value="setUnit"
      />
    </div>
    <p v-if="loading" role="status" class="ledger-flow-note s-muted">Loading…</p>
    <p v-else-if="!available" role="status" class="ledger-flow-note s-muted">
      {{ error || "Unavailable" }}
      <button v-if="retryable && data?.retryable !== false" type="button" class="s-link" @click="load">
        Try again
      </button>
    </p>
    <div v-else class="ledger-flow-sides">
      <div v-for="side in sides" :key="side.key" class="min-w-0" :class="`ledger-flow-${side.key}`">
        <p :id="`bitcoin-${side.key}`" class="ledger-flow-head s-muted">
          <span>{{ side.title }}</span><span class="s-num">{{ side.total }}</span>
        </p>
        <ul v-if="side.visible" role="list" :aria-labelledby="`bitcoin-${side.key}`" class="ledger-flow-list">
          <li v-for="entry in side.rows.shown" :key="entry.index">
            <span class="ledger-flow-addr">
              <span :title="entry.address || undefined" class="truncate s-num" :class="{ 's-muted': !entry.address }">{{
                label(entry)
              }}</span>
              <span v-if="isOurs(entry)" class="ledger-chip">Ours</span>
              <CopyValue
                v-if="entry.address"
                :value="entry.address"
                :what="`address ${shortAddress(entry.address)}`"
                icon
              />
            </span>
            <span class="s-num whitespace-nowrap" :class="entry.value_sats === null ? 's-muted' : 'font-semibold'">{{
              entry.coinbase ? "" : satoshiText(entry.value_sats, unit)
            }}</span>
          </li>
        </ul>
        <!-- Folded, the last row: how many more, how many of them are ours, and their sum, where their one ribbon ends. -->
        <button
          v-if="side.visible && side.entries.length > CAP"
          type="button"
          class="s-link ledger-flow-more"
          :aria-expanded="expanded[side.key] ? 'true' : 'false'"
          @click="expanded[side.key] = !expanded[side.key]"
        >
          <template v-if="side.rows.rest">
            <span class="ledger-flow-addr">
              <span
                >+{{ side.rows.rest.count }} more<span class="sr-only"> {{ side.key }}</span></span
              >
              <span v-if="side.rows.rest.ours" class="ledger-chip">{{
                side.rows.rest.ours === side.rows.rest.count ? "Ours" : `${side.rows.rest.ours} ours`
              }}</span>
            </span>
            <span class="s-muted s-num">{{ satoshiText(side.rows.rest.sats, unit) }}</span>
          </template>
          <template v-else>Show fewer</template>
        </button>
        <p v-if="!side.visible" class="ledger-flow-withheld s-muted">Withheld</p>
      </div>
      <!-- Where the money went, drawn from the rows beside it; the rows say it all in words. -->
      <div v-if="drawing" class="ledger-flow-ribbons" aria-hidden="true">
        <svg
          :viewBox="`0 0 100 ${drawing.height}`"
          preserveAspectRatio="none"
          width="100%"
          :height="drawing.height"
          focusable="false"
        >
          <path
            v-for="(ribbon, at) in drawing.ribbons"
            :key="at"
            :d="ribbon.d"
            :class="`ledger-ribbon-${ribbon.tone}`"
            :stroke-width="ribbon.width"
            vector-effect="non-scaling-stroke"
          />
          <line
            x1="50"
            x2="50"
            :y1="drawing.hub[0]"
            :y2="drawing.hub[1]"
            class="ledger-ribbon-hub"
            vector-effect="non-scaling-stroke"
          />
          <line
            v-if="drawing.fee !== null"
            x1="50"
            x2="50"
            :y1="drawing.fee"
            :y2="drawing.fee + 10"
            class="ledger-ribbon-tick"
            vector-effect="non-scaling-stroke"
          />
        </svg>
        <span v-if="drawing.fee !== null" class="ledger-flow-fee" :style="{ top: `${drawing.fee + 12}px` }">Fee</span>
      </div>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from "vue";
import CopyValue from "./CopyValue.vue";
import Segmented from "./Segmented.vue";
import { shortAddress } from "../shared/addressDisplay";
import {
  feeSatoshis,
  flowRibbons,
  flowRows,
  opReturnText,
  readBitcoinFlow,
  satoshiText,
  showsFlowPanel,
  totalSatoshis,
  type BitcoinFlow,
  type BitcoinFlowEntry,
} from "../shared/bitcoinFlow";

// An injection gets record and resource; a transaction page also binds the unit and names its own addresses (ours).
const props = withDefaults(
  defineProps<{
    record?: Record<string, any> | null;
    resource?: { resourceId?: string } | null;
    unit?: "BTC" | "sat";
    ours?: string[];
    bare?: boolean;
  }>(),
  { record: null, resource: null, unit: undefined, ours: () => [], bare: false },
);
const emit = defineEmits<{
  (e: "update:unit", value: "BTC" | "sat"): void;
  (e: "flow", value: BitcoinFlow | null): void;
}>();

const UNITS = [
  { id: "BTC", label: "BTC" },
  { id: "sat", label: "sat" },
];
const CAP = 6;
const data = ref<BitcoinFlow | null>(null);
const error = ref("");
const loading = ref(false);
const retryable = ref(true);
const ownUnit = ref<"BTC" | "sat">("BTC");
const expanded = ref({ inputs: false, outputs: false });

const unit = computed(() => props.unit ?? ownUnit.value);
const supportedHint = computed(
  () => props.record?._chain_code === "bitcoin" || /^Bitcoin\b/i.test(String(props.record?.blockchain_id?.label ?? "")),
);
const showPanel = computed(() =>
  showsFlowPanel(data.value, loading.value || Boolean(error.value), supportedHint.value),
);
const available = computed(() => data.value?.status === "available" && !loading.value && !error.value);
const sides = computed(() =>
  (["inputs", "outputs"] as const).map((key) => {
    const entries = data.value?.[key] ?? [];
    const visible = Boolean(data.value?.[key === "inputs" ? "inputs_visible" : "outputs_visible"]);
    const sum = totalSatoshis(entries);
    return {
      key,
      title: key === "inputs" ? "Inputs" : "Outputs",
      entries,
      visible,
      rows: flowRows(entries, CAP, expanded.value[key], isOurs),
      total: visible && sum !== null ? satoshiText(sum, unit.value) : "",
    };
  }),
);
// Drawn only where both sides are read: the fee and the scale take both.
const drawing = computed(() => {
  const [inputs, outputs] = sides.value;
  return available.value && inputs.visible && outputs.visible
    ? flowRibbons(inputs.rows, outputs.rows, isOurs, feeSatoshis(inputs.entries, outputs.entries))
    : null;
});

function isOurs(entry: BitcoinFlowEntry) {
  return Boolean(entry.address && props.ours.includes(entry.address));
}

function setUnit(value: string) {
  ownUnit.value = value === "sat" ? "sat" : "BTC";
  emit("update:unit", ownUnit.value);
}

// An entry without an address: the block reward, an OP_RETURN's text, or a script.
function label(entry: BitcoinFlowEntry): string {
  if (entry.address) return shortAddress(entry.address);
  if (entry.coinbase) return "Coinbase";
  const text = opReturnText(entry.script_hex);
  return text
    ? text.length > 40
      ? `${text.slice(0, 40)}…`
      : text
    : entry.script_type === "nulldata"
      ? "Data"
      : "No address";
}

let request: AbortController | undefined;
async function load() {
  request?.abort();
  data.value = null;
  error.value = "";
  retryable.value = true;
  expanded.value = { inputs: false, outputs: false };
  emit("flow", null);
  if (!props.record?.id || !props.resource?.resourceId) {
    loading.value = false;
    return;
  }
  const controller = new AbortController();
  request = controller;
  loading.value = true;
  try {
    data.value = await readBitcoinFlow(
      props.resource.resourceId,
      String(props.record.id),
      AbortSignal.any([controller.signal, AbortSignal.timeout(30000)]),
    );
    emit("flow", data.value);
  } catch (failure) {
    if (controller.signal.aborted) return;
    const status = (failure as { status?: number }).status;
    // Sign-in, a role and a deployment without the evidence are answers, not outages.
    retryable.value = ![401, 403, 404].includes(status ?? 0);
    error.value =
      status === 401
        ? "Sign in again"
        : status === 403
          ? "Withheld"
          : status === 404
            ? "Not available here"
            : "Unavailable";
  } finally {
    if (!controller.signal.aborted) loading.value = false;
  }
}
// Mounted once per record: a re-read of the same record keeps its answer.
watch(() => [props.resource?.resourceId, props.record?.id], load, { immediate: true });
onBeforeUnmount(() => request?.abort());
</script>
