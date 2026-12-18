<template>
  <section aria-labelledby="assets-heading" :aria-busy="loading">
    <LiveUpdates :topics="['sweeps']" @change="reload(true)" />
    <h3 id="assets-heading" class="m-0 px-3 pb-2 pt-4 text-sm font-semibold">Assets</h3>
    <p v-if="error" role="alert" class="s-bad m-0 px-3 pb-2">{{ error }}</p>
    <p v-if="notice" role="status" class="s-good m-0 px-3 pb-2">{{ notice }}</p>
    <p v-if="!loading && !error && !assets.length" class="s-muted m-0 px-3 pb-2">No assets</p>
    <div v-if="assets.length" class="assets-scroll" role="region" aria-labelledby="assets-heading" tabindex="0">
      <table class="assets-table">
        <thead>
          <tr>
            <th scope="col">Asset</th>
            <th scope="col" class="assets-num">On chain</th>
            <th scope="col">Deposits</th>
            <th scope="col">Payouts</th>
            <th scope="col" class="assets-num">Sweep minimum</th>
            <th scope="col"><span class="sr-only">Actions</span></th>
          </tr>
        </thead>
        <tbody>
          <template v-for="asset in assets" :key="asset.id">
            <tr>
              <th scope="row">
                <span class="assets-name">
                  <img v-if="logoOf(asset)" :src="logoOf(asset)" alt="" class="h-5 w-5 shrink-0 object-contain" />
                  <a
                    v-if="mayOpenCoin"
                    :href="`${CONSOLE_BASE_URL}/resource/coins/show/${encodeURIComponent(asset.coin_id)}`"
                    class="assets-coin font-semibold"
                    :title="`${asset.symbol}: price sources`"
                    >{{ asset.symbol }}</a
                  >
                  <span v-else class="font-semibold">{{ asset.symbol }}</span>
                  <span class="s-muted assets-long">{{ asset.name }}</span>
                  <StatusMark v-if="asset.state !== 'active'" tone="warn" :word="stateLabel(asset.state)" />
                  <NoteMark
                    v-if="treasury?.[asset.id]?.note"
                    :text="treasury[asset.id].note"
                    :label="`About ${asset.symbol}`"
                  />
                </span>
              </th>
              <td class="assets-num" data-label="On chain">
                <span class="assets-figure"
                  >{{ treasury?.[asset.id]?.onChain ?? "—"
                  }}<span v-if="treasury?.[asset.id]?.ledger" class="assets-ledger"
                    >Ledger {{ treasury[asset.id].ledger }}</span
                  ></span
                >
              </td>
              <td v-for="capability in CAPABILITIES" :key="capability.id" :data-label="capability.label">
                <ReasonDoor
                  v-if="switches(asset)"
                  as="switch"
                  :switch-on="isOn(asset, capability.id)"
                  compact
                  :label="`${asset.symbol} ${capability.label.toLowerCase()}`"
                  :title="switchTitle(asset, capability)"
                  :note="switchNote(asset, capability)"
                  :path="`/assets/${encodeURIComponent(asset.id)}/capability`"
                  :body="{ capability: capability.id, enabled: !isOn(asset, capability.id) }"
                  :confirm="isOn(asset, capability.id) ? 'Turn off' : 'Turn on'"
                  :done="isOn(asset, capability.id) ? 'Turned off' : 'Turned on'"
                  @done="
                    reload(true);
                    emit('changed');
                  "
                />
                <template v-else>{{ isOn(asset, capability.id) ? "On" : "Off" }}</template>
              </td>
              <td class="assets-num" data-label="Sweep minimum">{{ policyText(asset) }}</td>
              <td class="assets-act">
                <button
                  v-if="maySweep && asset.state === 'active'"
                  type="button"
                  class="s-btn"
                  :aria-expanded="editing === asset.id ? 'true' : 'false'"
                  @click="openPolicy(asset)"
                >
                  Set<span class="sr-only"> {{ asset.symbol }} sweep minimum</span>
                </button>
                <button
                  v-if="mayConfigure && canEnable(asset.state)"
                  type="button"
                  class="s-btn"
                  :disabled="busy"
                  @click="openEnable(asset)"
                >
                  Enable<span class="sr-only"> {{ asset.symbol }}</span>
                </button>
              </td>
            </tr>
            <tr v-if="editing === asset.id || enabling === asset.id" class="assets-form-row">
              <td colspan="6">
                <form
                  v-if="editing === asset.id"
                  class="flex flex-wrap items-end gap-3"
                  @submit.prevent="savePolicy(asset)"
                >
                  <label class="w-36"
                    ><span class="s-muted mb-1 block">Sweep minimum, {{ asset.symbol }}</span
                    ><input v-model="policy.minimum" class="s-field" type="text" inputmode="decimal" autocomplete="off"
                  /></label>
                  <label class="w-28"
                    ><span class="s-muted mb-1 block">Keep</span
                    ><input v-model="policy.retain" class="s-field" type="text" inputmode="decimal" autocomplete="off"
                  /></label>
                  <label class="min-w-[14rem] flex-1"
                    ><span class="s-muted mb-1 block">Reason</span
                    ><input v-model="policy.reason" class="s-field" type="text" maxlength="200" autocomplete="off"
                  /></label>
                  <span class="flex flex-wrap gap-2">
                    <button type="button" class="s-btn" :disabled="busy" @click="editing = null">Cancel</button>
                    <button
                      v-if="policyOf(asset)"
                      type="button"
                      class="s-btn"
                      :disabled="busy || !policy.reason.trim()"
                      @click="removePolicy(asset)"
                    >
                      Remove
                    </button>
                    <button
                      type="submit"
                      class="s-btn s-btn-primary"
                      :disabled="busy || !policy.reason.trim() || !policy.minimum.trim()"
                    >
                      Save
                    </button>
                  </span>
                </form>

                <form
                  v-if="enabling === asset.id"
                  class="flex flex-wrap items-end gap-3"
                  @submit.prevent="submitEnable(asset)"
                >
                  <span class="flex min-h-[44px] items-center gap-4">
                    <label class="flex items-center gap-2"
                      ><input v-model="enable.deposit" type="checkbox" class="h-4 w-4" />Deposits</label
                    >
                    <label class="flex items-center gap-2"
                      ><input v-model="enable.withdraw" type="checkbox" class="h-4 w-4" />Payouts</label
                    >
                    <label v-if="sameCoin.asked" class="flex items-center gap-2"
                      ><input v-model="sameCoin.confirmed" type="checkbox" class="h-4 w-4" />Beside the active
                      {{ asset.symbol }}</label
                    >
                  </span>
                  <label class="min-w-[12rem] flex-1"
                    ><span class="s-muted mb-1 block">Verified by</span
                    ><input v-model="enable.verification_source" class="s-field" type="text" autocomplete="off"
                  /></label>
                  <label class="min-w-[12rem] flex-1"
                    ><span class="s-muted mb-1 block">Reason</span
                    ><input v-model="enable.reason" class="s-field" type="text" maxlength="200" autocomplete="off"
                  /></label>
                  <span class="flex flex-wrap gap-2">
                    <button type="button" class="s-btn" :disabled="busy" @click="enabling = null">Cancel</button>
                    <button type="submit" class="s-btn s-btn-primary" :disabled="busy">
                      Enable {{ asset.symbol }}
                    </button>
                  </span>
                </form>
              </td>
            </tr>
          </template>
        </tbody>
      </table>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import LiveUpdates from "./LiveUpdates.vue";
import NoteMark from "./NoteMark.vue";
import ReasonDoor from "./ReasonDoor.vue";
import StatusMark from "./StatusMark.vue";
import { can } from "../shared/can";
import { chainLogoSrc } from "../shared/chainLogo";
import { CONSOLE_BASE_URL } from "../shared/consoleUrl";
import { sweepPolicyText } from "../lib/chainStatus";
import { buildEnableRequest, canEnable } from "../lib/addToken";
import { ConsoleError, consoleGet, consolePost } from "../shared/api";
import type { CatalogAsset as NetworkAsset } from "../lib/catalogData";
import { removeSweepPolicy, setSweepPolicy, SweepRefusedError, type SweepAsset } from "../shared/sweeps";
import type { AssetFigures } from "../lib/networkPage";

// `sweep` is the parent's read of /sweeps/assets, `treasury` its custody figures by asset; on "changed" it reads again.
const props = defineProps<{
  networkId: string;
  adminUser?: unknown;
  sweep: { assets: SweepAsset[] } | null;
  treasury?: Record<string, AssetFigures>;
}>();
const emit = defineEmits<{ (e: "changed"): void }>();

// Routes and the backend enforce the same keys; these only decide rendering.
const mayConfigure = computed(() => can(props.adminUser, "custom:blockchains.configure"));
const maySweep = computed(() => can(props.adminUser, "custom:sweeps.run"));
// The coin's page, where its price sources are read and edited.
const mayOpenCoin = computed(() => can(props.adminUser, "coins:show"));

const loading = ref(false);
const busy = ref(false);
const error = ref("");
const notice = ref("");
const assets = ref<NetworkAsset[]>([]);
const editing = ref<string | null>(null);
const enabling = ref<string | null>(null);
const policy = ref({ minimum: "", retain: "0", reason: "" });
const enable = ref({ deposit: true, withdraw: false, verification_source: "", reason: "" });
// Another asset of the coin is active on the network: the door asks a person to say this one goes live beside it.
const sameCoin = ref({ asked: false, confirmed: false });

// A token's deposits and payouts switch here; the network's own coin pays every fee, so its stay on (the door refuses).
const CAPABILITIES = [
  { id: "deposit", label: "Deposits" },
  { id: "payout", label: "Payouts" },
] as const;
type Capability = (typeof CAPABILITIES)[number];
const isOn = (asset: NetworkAsset, capability: Capability["id"]) =>
  capability === "deposit" ? asset.deposit : asset.withdraw;
const switches = (asset: NetworkAsset) => mayConfigure.value && asset.state === "active" && asset.standard !== "native";
const switchTitle = (asset: NetworkAsset, capability: Capability) =>
  `Turn ${asset.symbol} ${capability.label.toLowerCase()} ${isOn(asset, capability.id) ? "off" : "on"}?`;
function switchNote(asset: NetworkAsset, capability: Capability): string {
  if (isOn(asset, capability.id)) {
    return capability.id === "deposit"
      ? `New customer addresses stop taking ${asset.symbol}. One that asked for it or already received it keeps taking it, and what it holds is still swept; a payment of it elsewhere waits in Cases for you.`
      : `New payouts of ${asset.symbol} are refused, and queued ones wait for an operator until payouts are on again or each is failed.`;
  }
  return capability.id === "deposit"
    ? `Customer addresses take ${asset.symbol} again, and an arrival of it waiting in Cases can be accepted.`
    : `Merchants can request payouts of ${asset.symbol} again, and queued ones go out.`;
}

const logoOf = (asset: NetworkAsset) =>
  can(props.adminUser, "custom:reference.read") ? chainLogoSrc(asset.logo_url) : "";
const stateLabel = (state: string) => state.charAt(0).toUpperCase() + state.slice(1).replaceAll("_", " ");
const policyOf = (asset: NetworkAsset) =>
  props.sweep?.assets.find((row) => row.id === asset.id && row.minimum_sweep_amount !== null);
const policyText = (asset: NetworkAsset) => {
  const found = policyOf(asset);
  return found ? sweepPolicyText(found.minimum_sweep_amount, found.retain_amount) : "—";
};

// A signal reloads quietly and keeps the list if it fails: `error` may be holding the last action's refusal.
async function reload(quiet = false) {
  if (!quiet) loading.value = true;
  try {
    const body = await consoleGet<{ data?: NetworkAsset[] } | null>(
      `/networks/${encodeURIComponent(props.networkId)}/assets`,
    );
    assets.value = (body?.data ?? [])
      .slice()
      .sort((a, b) =>
        (a.standard === "native") !== (b.standard === "native")
          ? a.standard === "native"
            ? -1
            : 1
          : a.symbol.localeCompare(b.symbol),
      );
  } catch (cause) {
    if (!quiet) error.value = cause instanceof Error ? cause.message : "Could not read the network's assets.";
  } finally {
    if (!quiet) loading.value = false;
  }
}

function openPolicy(asset: NetworkAsset) {
  const found = policyOf(asset);
  editing.value = editing.value === asset.id ? null : asset.id;
  enabling.value = null;
  policy.value = { minimum: found?.minimum_sweep_amount ?? "", retain: found?.retain_amount ?? "0", reason: "" };
  error.value = notice.value = "";
}

function openEnable(asset: NetworkAsset) {
  enabling.value = asset.id;
  editing.value = null;
  enable.value = { deposit: true, withdraw: false, verification_source: "", reason: "" };
  sameCoin.value = { asked: false, confirmed: false };
  error.value = notice.value = "";
}

/** Nothing is applied optimistically: the list shows what the backend last confirmed. */
async function change(action: () => Promise<unknown>, done: string) {
  if (busy.value) return;
  busy.value = true;
  error.value = notice.value = "";
  try {
    await action();
    editing.value = enabling.value = null;
    notice.value = done;
    emit("changed");
  } catch (cause) {
    error.value =
      cause instanceof SweepRefusedError
        ? `Refused: ${cause.message}`
        : cause instanceof Error
          ? cause.message
          : "The backend did not accept the change.";
  } finally {
    busy.value = false;
  }
}

// The lane reads a minimum at its next tick: nothing waits for a restart.
const savePolicy = (asset: NetworkAsset) =>
  change(
    () =>
      setSweepPolicy(
        asset.id,
        policy.value.minimum.trim(),
        policy.value.retain.trim() || "0",
        policy.value.reason.trim(),
      ),
    `${asset.symbol} sweep minimum saved`,
  );

const removePolicy = (asset: NetworkAsset) =>
  change(() => removeSweepPolicy(asset.id, policy.value.reason.trim()), `${asset.symbol} sweeping stopped`);

const submitEnable = (asset: NetworkAsset) =>
  change(async () => {
    const built = buildEnableRequest(enable.value);
    if (!built.ok) throw new Error(built.error);
    try {
      await consolePost(
        `/networks/${encodeURIComponent(props.networkId)}/assets/${encodeURIComponent(asset.id)}/enable`,
        sameCoin.value.confirmed ? { ...built.body, confirm_same_coin: true } : built.body,
      );
    } catch (cause) {
      if (cause instanceof ConsoleError && cause.code === "coin_already_active") sameCoin.value.asked = true;
      throw cause;
    }
    await reload();
  }, `${asset.symbol} enabled`);

onMounted(() => reload());
</script>

<style scoped>
/* A real table, one row per asset; in a narrow column each row stacks, its labels drawn before its cells. */
.assets-scroll {
  overflow-x: auto;
  container-type: inline-size;
}
.assets-table {
  width: 100%;
  border-collapse: collapse;
  font-size: 14px;
  line-height: 20px;
  color: #e9eef4;
}
.assets-table th,
.assets-table td {
  padding: 8px 12px;
  border-top: 1px solid #212b35;
  text-align: left;
  vertical-align: middle;
  white-space: nowrap;
}
.assets-table thead th {
  padding-top: 4px;
  padding-bottom: 4px;
  border-top: 0;
  color: #9aa7b4;
  font-weight: 400;
}
.assets-table tbody th {
  font-weight: 400;
}
.assets-name {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  min-height: 28px;
}
/* A 44 x 44 target around a short symbol (WCAG 2.5.5): the margins take the padding back, so nothing moves. */
.assets-coin {
  color: #7fb3ff;
  padding: 12px 9px;
  margin: -12px -9px;
}
.assets-table .assets-num {
  text-align: right;
  font-variant-numeric: tabular-nums;
}
.assets-table td.assets-num {
  font-weight: 600;
}
.assets-figure {
  display: inline-flex;
  flex-direction: column;
  align-items: flex-end;
}
.assets-ledger {
  color: #9aa7b4;
  font-weight: 400;
}
.assets-act {
  width: 1%;
  text-align: right;
}
.assets-act .s-btn + .s-btn {
  margin-left: 8px;
}
.assets-form-row td {
  padding: 12px;
  border-top: 0;
  white-space: normal;
}
@container (width < 600px) {
  .assets-table,
  .assets-table tbody,
  .assets-table tr,
  .assets-table th,
  .assets-table td {
    display: block;
  }
  .assets-table thead {
    display: none;
  }
  .assets-table tbody tr:not(.assets-form-row) {
    padding: 8px 0;
    border-top: 1px solid #212b35;
  }
  .assets-table th,
  .assets-table td {
    border-top: 0;
    padding: 2px 12px;
  }
  .assets-table td[data-label] {
    display: flex;
    justify-content: space-between;
    gap: 16px;
  }
  .assets-table td[data-label]::before {
    content: attr(data-label);
    color: #9aa7b4;
    font-weight: 400;
  }
  .assets-long {
    display: none;
  }
  .assets-act {
    width: auto;
    text-align: left;
  }
}
</style>
