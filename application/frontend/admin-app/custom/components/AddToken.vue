<template>
  <!-- An item of the Networks page's Add menu, or the Assets page's top bar button: either is the dialog's trigger. -->
  <span v-if="mayConfigure" :class="trigger === 'button' ? 'inline-flex' : 'block'">
    <Dialog class="w-[480px] max-w-[calc(100vw-32px)]" header="Add token" :buttons="dialogButtons">
      <template #trigger>
        <button v-if="trigger === 'button'" type="button" class="s-btn" aria-haspopup="dialog" @click="openDialog">
          <svg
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
            <path d="M12 5v14M5 12h14" />
          </svg>
          Add token
        </button>
        <button v-else type="button" class="s-item" @click="openDialog">Add token</button>
      </template>

      <div class="space-y-4">
        <p v-if="loadError" role="alert" class="s-bad m-0">{{ loadError }}</p>
        <template v-if="!result?.ok">
          <div>
            <label class="s-muted mb-1 block">Network</label>
            <Select
              class="w-full"
              v-model="networkId"
              :options="networkOptions"
              placeholder="Select a network"
              @update:modelValue="resetLookup"
            />
          </div>
          <div>
            <label class="s-muted mb-1 block">Contract</label>
            <Input type="text" fullWidth v-model="contract" placeholder="0x… or T…" @update:modelValue="resetLookup" />
          </div>
          <p class="s-warn m-0 flex items-center gap-1.5">
            <svg
              width="16"
              height="16"
              viewBox="0 0 24 24"
              fill="none"
              stroke="currentColor"
              stroke-width="2"
              stroke-linecap="round"
              stroke-linejoin="round"
              aria-hidden="true"
              class="flex-none"
            >
              <path d="M12 3.8 2.8 19.5h18.4zM12 9.8v4.6M12 17v.2" />
            </svg>
            <span
              ><span class="sr-only">Warning: </span
              >{{
                suggestion && coinMode === "existing"
                  ? "Attach only its real contract"
                  : "Check the contract on the explorer"
              }}</span
            >
          </p>
          <p v-if="lookupError" role="alert" class="s-bad m-0">{{ lookupError }}</p>

          <template v-if="described">
            <dl class="m-0 flex flex-wrap gap-x-6 gap-y-3 border-y border-consoleLine py-3">
              <div>
                <dt class="s-muted">Standard</dt>
                <dd class="m-0 font-semibold">{{ described.standard }}</dd>
              </div>
              <div>
                <dt class="s-muted">Name</dt>
                <dd class="m-0 font-semibold">{{ described.name }}</dd>
              </div>
              <div>
                <dt class="s-muted">Symbol</dt>
                <dd class="m-0 font-semibold">{{ described.symbol }}</dd>
              </div>
              <div>
                <dt class="s-muted">Decimals</dt>
                <dd class="m-0 font-semibold tabular-nums">{{ described.decimals }}</dd>
              </div>
            </dl>
            <p v-if="described.already_admitted" class="s-warn m-0">
              Already added ({{ assetStateLabel(described.state) }}). Enable it on
              <a :href="networkHref" class="underline">the network page</a>.
            </p>
            <template v-else>
              <div>
                <p class="s-muted m-0 mb-1">Asset</p>
                <Segmented
                  v-model="coinMode"
                  label="Asset"
                  :options="[
                    { id: 'existing', label: 'Existing asset' },
                    { id: 'new', label: 'New asset' },
                  ]"
                />
              </div>
              <Select
                v-if="coinMode === 'existing'"
                class="w-full"
                v-model="coinCode"
                :options="coinOptions"
                placeholder="Select an asset"
              />
              <div v-else class="grid gap-3 sm:grid-cols-3">
                <label class="block"
                  ><span class="s-muted mb-1 block">Code</span><Input type="text" fullWidth v-model="newCode"
                /></label>
                <label class="block"
                  ><span class="s-muted mb-1 block">Name</span><Input type="text" fullWidth v-model="newName"
                /></label>
                <label class="block"
                  ><span class="s-muted mb-1 block">Symbol</span><Input type="text" fullWidth v-model="newSymbol"
                /></label>
              </div>
              <label class="block"
                ><span class="s-muted mb-1 block">Reason</span><Input type="text" fullWidth v-model="reason"
              /></label>
            </template>
          </template>
          <p v-if="note" class="s-muted m-0">{{ note }}</p>
        </template>
        <p v-if="result" role="alert" class="m-0" :class="result.ok ? 's-good font-semibold' : 's-bad'">
          {{ result.message }}
        </p>
      </div>
    </Dialog>
  </span>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import { Dialog, Input, Select } from "@/afcl";
import Segmented from "./Segmented.vue";
import { can } from "../shared/can";
import {
  assetStateLabel,
  buildAdmitRequest,
  buildCoinRequest,
  describeAdmitResult,
  prefillFor,
  reasonError,
  type CoinRow,
  type NetworkRow,
  type TokenDescription,
} from "../lib/addToken";
import { consoleGet, consoleReply, errorMessageOf } from "../shared/api";

const props = withDefaults(defineProps<{ adminUser?: unknown; trigger?: "item" | "button" }>(), {
  adminUser: undefined,
  trigger: "item",
});
// An admitted token: the page that holds this dialog re-reads what it lists.
const emit = defineEmits<{ (e: "done"): void }>();

// The console route and the backend enforce the same key; this only decides rendering.
const mayConfigure = computed(() => can(props.adminUser, "custom:blockchains.configure"));

const networks = ref<NetworkRow[]>([]);
const coins = ref<CoinRow[]>([]);
const loadError = ref("");

const networkId = ref<string>("");
const contract = ref("");
const lookingUp = ref(false);
const lookupError = ref("");
const described = ref<TokenDescription | null>(null);

const coinMode = ref<string>("new");
const suggestion = ref<CoinRow | null>(null);
const coinCode = ref<string>("");
const newCode = ref("");
const newName = ref("");
const newSymbol = ref("");
const reason = ref("");

const busy = ref(false);
const note = ref("");
const result = ref<{ ok: boolean; message: string } | null>(null);

const networkOptions = computed(() =>
  networks.value.map((n) => ({ label: n.network ? `${n.name} (${n.network})` : n.name, value: n.id })),
);
const coinOptions = computed(() =>
  coins.value.map((c) => ({ label: `${c.symbol} — ${c.name} (${c.code})`, value: c.code })),
);
const networkHref = computed(() => `/admin/resource/blockchains/show/${encodeURIComponent(networkId.value)}`);
const canLookUp = computed(() => networkId.value !== "" && contract.value.trim() !== "");

const chosenCoin = computed(() =>
  coinMode.value === "existing" ? coinCode.value : newCode.value.trim().toLowerCase(),
);
const canConfirm = computed(
  () =>
    described.value !== null &&
    !described.value.already_admitted &&
    chosenCoin.value !== "" &&
    (coinMode.value === "existing" || (newName.value.trim() !== "" && newSymbol.value.trim() !== "")) &&
    reasonError(reason.value) === null,
);

// Look up first, then Add token; the main action is always last.
const dialogButtons = computed(() =>
  result.value?.ok || described.value?.already_admitted
    ? [{ label: "Close", onclick: (dialog: { hide: () => void }) => dialog.hide() }]
    : [
        {
          label: "Cancel",
          onclick: (dialog: { hide: () => void }) => dialog.hide(),
          options: { variant: "secondary" },
        },
        described.value
          ? {
              label: "Add token",
              onclick: () => void confirm(),
              options: { disabled: !canConfirm.value || busy.value, loader: busy.value },
            }
          : {
              label: "Look up",
              onclick: () => void lookUp(),
              options: { disabled: !canLookUp.value || lookingUp.value, loader: lookingUp.value },
            },
      ],
);

function resetLookup() {
  described.value = null;
  lookupError.value = "";
  result.value = null;
  note.value = "";
}

async function openDialog() {
  loadError.value = "";
  networkId.value = "";
  contract.value = "";
  reason.value = "";
  resetLookup();
  try {
    const [catalog, coinList] = await Promise.all([
      consoleGet<{ networks?: NetworkRow[] }>("/catalog"),
      consoleGet<{ data?: CoinRow[] }>("/coins"),
    ]);
    networks.value = catalog.networks ?? [];
    coins.value = coinList.data ?? [];
  } catch (err) {
    loadError.value = `Could not load networks and assets: ${err instanceof Error ? err.message : String(err)}`;
  }
}

async function lookUp() {
  if (lookingUp.value || !canLookUp.value) return;
  lookingUp.value = true;
  resetLookup();
  // An answer for a network or contract the form no longer holds is dropped, a refusal too: Look up again.
  const asked = { networkId: networkId.value, contract: contract.value.trim() };
  const stale = () => networkId.value !== asked.networkId || contract.value.trim() !== asked.contract;
  try {
    const reply = await consoleReply(
      "GET",
      `/networks/${encodeURIComponent(asked.networkId)}/assets/describe?contract=${encodeURIComponent(asked.contract)}`,
    );
    if (stale()) return;
    if (!reply.ok) {
      lookupError.value = errorMessageOf(reply.body, reply.status);
      return;
    }
    const token = { ...(reply.body as TokenDescription), network_id: asked.networkId };
    const prefilled = prefillFor(coins.value, token);
    described.value = token;
    suggestion.value = prefilled.suggestion;
    coinMode.value = prefilled.mode;
    coinCode.value = prefilled.coin;
    newCode.value = prefilled.newCoin.code;
    newName.value = prefilled.newCoin.name;
    newSymbol.value = prefilled.newCoin.symbol;
  } catch (err) {
    if (!stale()) lookupError.value = err instanceof Error ? err.message : String(err);
  } finally {
    lookingUp.value = false;
  }
}

// Coin first, then the admission; a coin that already exists is not a failure.
async function confirm() {
  if (busy.value || !described.value) return;
  // The token as looked up: its contract and decimals go to the network they were read on, whatever the form holds now.
  const token = described.value;
  const admit = buildAdmitRequest({
    contract: token.contract,
    coin: chosenCoin.value,
    decimals: token.decimals,
    reason: reason.value,
  });
  if (!admit.ok) {
    result.value = { ok: false, message: admit.error };
    return;
  }
  busy.value = true;
  result.value = null;
  note.value = "";
  try {
    if (coinMode.value === "new") {
      const coin = buildCoinRequest({ code: newCode.value, name: newName.value, symbol: newSymbol.value });
      if (!coin.ok) {
        result.value = { ok: false, message: coin.error };
        return;
      }
      const created = await consoleReply("POST", "/coins", coin.body);
      if (created.status === 409) {
        note.value = `${coin.body.code} already exists; using it.`;
      } else if (created.status !== 201) {
        result.value = { ok: false, message: `Asset not created: ${errorMessageOf(created.body, created.status)}` };
        return;
      }
    }
    const admitted = await consoleReply("POST", `/networks/${encodeURIComponent(token.network_id)}/assets`, admit.body);
    result.value = describeAdmitResult(admitted.status, admitted.body);
    if (result.value.ok) emit("done");
  } catch (err) {
    result.value = { ok: false, message: err instanceof Error ? err.message : String(err) };
  } finally {
    busy.value = false;
  }
}
</script>
