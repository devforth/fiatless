<template>
  <!-- AdminForth's modal trigger wrapper is w-full; inside an inline-flex it
       shrinks to the button, so two dialogs share the list page's button row. -->
  <span v-if="mayConfigure" class="inline-flex">
  <Dialog class="w-[640px] max-w-[calc(100vw-32px)]" header="Add token" :buttons="dialogButtons">
    <template #trigger>
      <Button class="h-8" variant="secondary" @click="openDialog" icon="flowbite:plus-solid">Add token</Button>
    </template>

    <div class="space-y-4 p-4 text-sm">
      <p v-if="loadError" role="alert" class="rounded border border-pillNegativeEdge p-3 text-consoleNegative">
        {{ loadError }}
      </p>

      <div>
        <label class="mb-1 block font-medium text-consoleText text-consoleTextDim">Network</label>
        <Select class="w-full" v-model="networkId" :options="networkOptions" placeholder="Select a network" @update:modelValue="resetLookup" />
      </div>
      <div>
        <label class="mb-1 block font-medium text-consoleText text-consoleTextDim">Contract address</label>
        <Input type="text" fullWidth v-model="contract" placeholder="0x… or T…" @update:modelValue="resetLookup" />
      </div>
      <p class="rounded border border-pillWarningEdge p-3 text-consoleWarning">
        Anyone can deploy a token, including a copy of an existing one. Attaching a contract to an existing coin
        makes Fiatless credit that coin for it. Verify the contract on the network's explorer before you confirm.
      </p>
      <div class="flex flex-wrap items-center gap-3">
        <Button variant="secondary" :disabled="!canLookUp || lookingUp" :loader="lookingUp" @click="() => void lookUp()">Look up</Button>
        <span v-if="lookupError" role="alert" class="text-consoleNegative">{{ lookupError }}</span>
      </div>

      <div v-if="described" class="rounded border border-consoleLine p-3 border-consoleLineStrong">
        <p class="font-medium">What the chain says</p>
        <dl class="mt-2 grid grid-cols-[auto_1fr] gap-x-4 gap-y-1">
          <dt class="text-consoleTextDim">Standard</dt>
          <dd>{{ described.standard }}</dd>
          <dt class="text-consoleTextDim">Contract</dt>
          <dd><code class="break-all">{{ described.contract }}</code></dd>
          <dt class="text-consoleTextDim">Name</dt>
          <dd>{{ described.name }}</dd>
          <dt class="text-consoleTextDim">Symbol</dt>
          <dd>{{ described.symbol }}</dd>
          <dt class="text-consoleTextDim">Decimals</dt>
          <dd class="tabular-nums">{{ described.decimals }}</dd>
        </dl>
        <p v-if="described.already_admitted" class="mt-3 rounded border border-pillWarningEdge p-2 text-consoleWarning">
          Already admitted on this network, state <code>{{ described.state ?? "unknown" }}</code>. There is nothing to add;
          enable or inspect it on <a :href="networkHref" class="underline">the network's page</a>.
        </p>
      </div>

      <template v-if="described && !described.already_admitted">
        <fieldset class="space-y-2">
          <legend class="font-medium">Ledger coin</legend>
          <p v-if="suggestion" class="rounded border border-pillWarningEdge p-2 text-consoleWarning">
            Same symbol as {{ suggestion.name }} ({{ suggestion.code }}). Only attach if this is that coin's real contract on this network.
          </p>
          <label class="flex items-center gap-2">
            <input type="radio" value="existing" v-model="coinMode" />
            Existing coin
          </label>
          <div v-if="coinMode === 'existing'" class="ml-6">
            <Select class="w-full" v-model="coinCode" :options="coinOptions" placeholder="Select a coin" />
          </div>
          <label class="flex items-center gap-2">
            <input type="radio" value="new" v-model="coinMode" />
            New coin
          </label>
          <div v-if="coinMode === 'new'" class="ml-6 grid gap-2 sm:grid-cols-3">
            <label class="block">
              <span class="mb-1 block text-xs font-medium text-consoleText text-consoleTextDim">Code</span>
              <Input type="text" fullWidth v-model="newCode" />
            </label>
            <label class="block">
              <span class="mb-1 block text-xs font-medium text-consoleText text-consoleTextDim">Name</span>
              <Input type="text" fullWidth v-model="newName" />
            </label>
            <label class="block">
              <span class="mb-1 block text-xs font-medium text-consoleText text-consoleTextDim">Symbol</span>
              <Input type="text" fullWidth v-model="newSymbol" />
            </label>
          </div>
        </fieldset>

        <label class="block">
          <span class="mb-1 block font-medium text-consoleText text-consoleTextDim">Reason</span>
          <Input type="text" fullWidth v-model="reason" placeholder="Why this token is admitted on this network" />
          <span class="mt-1 block text-consoleTextDim">
            Required, 1–{{ REASON_MAX_LENGTH }} characters; recorded against your name in the console audit trail and on the backend's.
          </span>
        </label>
      </template>

      <p v-if="note" class="text-consoleTextDim">{{ note }}</p>
      <p
        v-if="result"
        role="alert"
        class="rounded border p-3"
        :class="result.ok ? 'border-pillPositiveEdge text-consolePositive text-consolePositive' : 'border-pillNegativeEdge text-consoleNegative text-consoleNegative'"
      >
        {{ result.message }}
      </p>
    </div>
  </Dialog>
  </span>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import { Button, Dialog, Input, Select } from "@/afcl";
import { can } from "./can";
import {
  REASON_MAX_LENGTH,
  buildAdmitRequest,
  buildCoinRequest,
  describeAdmitResult,
  describeErrorText,
  prefillFor,
  reasonError,
  type CoinRow,
  type NetworkRow,
  type TokenDescription,
} from "./addToken";

const props = defineProps<{ adminUser?: unknown }>();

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

const coinMode = ref<"existing" | "new">("new");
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
const coinOptions = computed(() => coins.value.map((c) => ({ label: `${c.symbol} — ${c.name} (${c.code})`, value: c.code })));
const networkHref = computed(() => `/admin/resource/blockchains/show/${encodeURIComponent(networkId.value)}`);
const canLookUp = computed(() => networkId.value !== "" && contract.value.trim() !== "");

const chosenCoin = computed(() => (coinMode.value === "existing" ? coinCode.value : newCode.value.trim().toLowerCase()));
const canConfirm = computed(
  () =>
    described.value !== null &&
    !described.value.already_admitted &&
    chosenCoin.value !== "" &&
    (coinMode.value === "existing" || (newName.value.trim() !== "" && newSymbol.value.trim() !== "")) &&
    reasonError(reason.value) === null,
);

const dialogButtons = computed(() =>
  result.value?.ok
    ? [{ label: "Close", onclick: (dialog: { hide: () => void }) => dialog.hide() }]
    : [
        {
          label: "Confirm",
          onclick: () => void confirm(),
          options: { disabled: !canConfirm.value || busy.value, loader: busy.value },
        },
        // Secondary, not the same button as Confirm: the two sat side by side
        // in identical primary styling on a door that admits a token.
        {
          label: "Cancel",
          onclick: (dialog: { hide: () => void }) => dialog.hide(),
          options: { variant: "secondary" },
        },
      ],
);

async function readJson<T>(response: Response): Promise<T> {
  const body: unknown = await response.json().catch(() => null);
  if (!response.ok) throw new Error(describeErrorText(response.status, body));
  return body as T;
}

const postJSON = (payload: unknown): RequestInit => ({
  method: "POST",
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify(payload),
});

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
    // ponytail: one page of 100 networks; page with next_cursor if a deployment ever holds more.
    const [networkPage, coinList] = await Promise.all([
      fetch("/admin/api/networks?limit=100", { cache: "no-store" }).then((r) => readJson<{ data?: NetworkRow[] }>(r)),
      fetch("/admin/api/coins", { cache: "no-store" }).then((r) => readJson<{ coins?: CoinRow[] }>(r)),
    ]);
    networks.value = networkPage.data ?? [];
    coins.value = coinList.coins ?? [];
  } catch (err) {
    loadError.value = `Could not load the networks and coins: ${err instanceof Error ? err.message : String(err)}`;
  }
}

async function lookUp() {
  if (lookingUp.value || !canLookUp.value) return;
  lookingUp.value = true;
  resetLookup();
  try {
    const response = await fetch(
      `/admin/api/blockchains/${encodeURIComponent(networkId.value)}/tokens/describe?contract=${encodeURIComponent(contract.value.trim())}`,
      { cache: "no-store" },
    );
    const body: unknown = await response.json().catch(() => null);
    if (!response.ok) {
      lookupError.value = describeErrorText(response.status, body);
      return;
    }
    const token = body as TokenDescription;
    const prefilled = prefillFor(coins.value, token);
    described.value = token;
    suggestion.value = prefilled.suggestion;
    coinMode.value = prefilled.mode;
    coinCode.value = prefilled.coin;
    newCode.value = prefilled.newCoin.code;
    newName.value = prefilled.newCoin.name;
    newSymbol.value = prefilled.newCoin.symbol;
  } catch (err) {
    lookupError.value = err instanceof Error ? err.message : String(err);
  } finally {
    lookingUp.value = false;
  }
}

/**
 * New coin first, then the admission; a coin that already exists is not a
 * failure, the admission proceeds against it. Nothing is sent twice: `busy`
 * disables Confirm and returns early for the duration.
 */
async function confirm() {
  if (busy.value || !described.value) return;
  const admit = buildAdmitRequest({
    contract: described.value.contract,
    coin: chosenCoin.value,
    decimals: described.value.decimals,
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
      const created = await fetch("/admin/api/coins", postJSON(coin.body));
      const body: unknown = await created.json().catch(() => null);
      if (created.status === 409) {
        note.value = `Coin ${coin.body.code} already exists; continuing with it.`;
      } else if (created.status !== 201) {
        result.value = { ok: false, message: `The coin was not created: ${describeErrorText(created.status, body)}` };
        return;
      }
    }
    const response = await fetch(`/admin/api/blockchains/${encodeURIComponent(networkId.value)}/assets`, postJSON(admit.body));
    const body: unknown = await response.json().catch(() => null);
    result.value = describeAdmitResult(response.status, body);
  } catch (err) {
    result.value = { ok: false, message: err instanceof Error ? err.message : String(err) };
  } finally {
    busy.value = false;
  }
}
</script>
