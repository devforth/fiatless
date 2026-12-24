<template>
  <main class="console-page" :aria-busy="loading">
    <div class="console-stack">
      <p v-if="!canReceive" class="s-card s-muted m-0 flex min-h-[72px] items-center px-6 py-3">{{ ASK_TO_TOP_UP }}</p>
      <template v-else>
        <p v-if="error" role="alert" class="s-bad m-0">{{ error }}</p>
        <section aria-labelledby="receive-pick" class="s-tile receive-pick">
          <h2 id="receive-pick" class="sr-only">Coin and network</h2>
          <div ref="coinBox" class="receive-coin">
            <p id="receive-coin-label" class="s-label">Coin</p>
            <button
              ref="coinButton"
              type="button"
              class="s-picker"
              :aria-expanded="open ? 'true' : 'false'"
              aria-controls="receive-coins"
              aria-labelledby="receive-coin-label receive-coin-value"
              @click="toggle"
            >
              <span id="receive-coin-value" class="flex min-w-0 items-center gap-2">
                <span class="font-semibold">{{ coin?.symbol ?? "Choose a coin" }}</span>
                <span v-if="coin?.name" class="s-muted truncate">{{ coin.name }}</span>
              </span>
              <Icon :name="open ? 'up' : 'down'" class="ml-auto flex-none" style="color: #9aa7b4" />
            </button>
            <div v-if="open" id="receive-coins" class="s-pop">
              <div class="relative">
                <label for="receive-search" class="sr-only">Search coins</label>
                <Icon name="search" class="absolute left-3 top-[14px]" style="color: #9aa7b4" />
                <input
                  id="receive-search"
                  v-model="search"
                  type="search"
                  class="s-field receive-search"
                  placeholder="Name or symbol"
                  autocomplete="off"
                  spellcheck="false"
                />
              </div>
              <ul role="list" aria-labelledby="receive-coin-label">
                <li v-for="entry in found" :key="entry.id">
                  <button
                    type="button"
                    class="s-item"
                    :aria-pressed="entry.id === coin?.id ? 'true' : 'false'"
                    @click="pick(entry.id)"
                  >
                    <span class="font-semibold">{{ entry.symbol }}</span>
                    <span class="s-muted">{{ entry.name }}</span>
                    <Icon v-if="entry.id === coin?.id" name="check" class="ml-auto flex-none" style="color: #e9eef4" />
                  </button>
                </li>
              </ul>
              <p v-if="!found.length" class="s-muted m-0 flex min-h-[44px] items-center px-3">No coin found</p>
            </div>
          </div>
          <div v-if="coin" class="flex min-w-0 flex-[999_1_320px] flex-col items-start gap-2">
            <p class="s-label">Network</p>
            <Segmented
              :model-value="network?.id ?? ''"
              label="Network"
              :options="coin.networks.map((entry) => ({ id: entry.id, label: entry.title, chain: entry.chain }))"
              @update:model-value="chooseNetwork"
            />
          </div>
          <p class="sr-only" role="status">{{ live }}</p>
        </section>

        <div v-if="shown" class="s-card overflow-hidden">
          <section aria-labelledby="receive-address" class="receive-address flex flex-wrap items-stretch gap-6">
            <div class="flex min-w-0 flex-[1_1_320px] flex-col items-start gap-6">
              <div class="flex max-w-full flex-col gap-2">
                <h2 id="receive-address" class="s-label">
                  Address<span class="sr-only"> for {{ coin!.symbol }} on {{ network!.title }}</span>
                </h2>
                <p class="m-0 text-[20px] font-semibold leading-7 tabular-nums [overflow-wrap:anywhere]">{{ shown }}</p>
                <p v-if="network!.tagged" class="m-0 flex flex-wrap gap-x-2">
                  <span class="s-muted">Destination tag</span><span class="font-semibold">None</span>
                </p>
                <p class="s-warn m-0 flex items-center gap-1.5">
                  <Icon name="warning" class="flex-none" />
                  <span><span class="sr-only">Warning: </span>{{ sendOnly(coin!, network!) }}</span>
                </p>
              </div>
              <CopyValue :value="shown" primary />
            </div>
            <figure v-if="qr" class="m-0 flex flex-none flex-col items-center">
              <img :src="qr" alt="QR code of this address" width="168" height="168" class="block rounded-lg" />
            </figure>
          </section>
          <a v-if="due" :href="due.href" class="s-row receive-due">
            <span class="s-what"><span class="sr-only">Waiting: </span>{{ due.what }}</span>
            <span class="s-short">
              <Icon name="warning" class="flex-none" />
              {{ due.short }}
            </span>
            <Icon name="chevron" class="ml-auto flex-none" style="color: #9aa7b4" />
          </a>
        </div>
      </template>
    </div>
  </main>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import QRCode from "qrcode";
import { useCoreStore } from "@/stores/core";
import Icon from "../components/Icon.vue";
import CopyValue from "../components/CopyValue.vue";
import Segmented from "../components/Segmented.vue";
import { can } from "../shared/can";
import { CONSOLE_BASE_URL } from "../shared/consoleUrl";
import { consoleGet, consolePost } from "../shared/api";
import {
  chosenNetwork,
  findCoins,
  payoutDue,
  preselected,
  receiveCoins,
  sendOnly,
  type ReceiveNetwork,
  type WaitingPayout,
} from "../lib/receive";
import { ASK_TO_TOP_UP, RECEIVE_KEY, type Shortfall } from "../shared/treasuryReceive";

const core = useCoreStore();
const route = useRoute();
const router = useRouter();
const canReceive = computed(() => can(core.adminUser, RECEIVE_KEY));

const networks = ref<ReceiveNetwork[]>([]);
const coins = computed(() => receiveCoins(networks.value));
const coinId = ref<string | null>(null);
const wantedNetwork = ref<string | null>(null);
const coin = computed(() => coins.value.find((entry) => entry.id === coinId.value) ?? null);
const network = computed(() => chosenNetwork(coin.value, wantedNetwork.value));
// One reveal per network: the treasury's address is the network's, and each reveal is an audit row.
const addresses = ref<Record<string, string>>({});
const shown = computed(() => (network.value ? (addresses.value[network.value.id] ?? "") : ""));
const qr = ref("");
const loading = ref(false);
const error = ref("");
const open = ref(false);
const search = ref("");
const found = computed(() => findCoins(coins.value, search.value));
const coinButton = ref<HTMLButtonElement | null>(null);
const coinBox = ref<HTMLElement | null>(null);
const shortfalls = ref<Shortfall[]>([]);
const payouts = ref<WaitingPayout[]>([]);

const live = computed(() => {
  if (open.value && !found.value.length) return "No coin found.";
  if (coin.value && network.value) return `${coin.value.symbol} on ${network.value.title}.`;
  return coin.value ? `Choose a network for ${coin.value.symbol}.` : "";
});

// A payout of this coin waiting on this network's treasury: its page, or the list when several wait.
const due = computed(() => {
  const item = payoutDue({
    shortfalls: shortfalls.value,
    payouts: payouts.value,
    networks: networks.value,
    coin: coin.value,
    network: network.value,
    canOpen: can(core.adminUser, "withdrawals:show"),
  });
  return (
    item && {
      ...item,
      href: item.payout
        ? `${CONSOLE_BASE_URL}/resource/withdrawals/show/${encodeURIComponent(item.payout)}`
        : `${CONSOLE_BASE_URL}/resource/withdrawals`,
    }
  );
});

const read = (path: `/${string}`) => consoleGet<any>(path);

// Fetched once per choice, never on a live signal; a POST, which the console records as a reveal.
async function reveal() {
  const target = network.value;
  if (!coin.value || !target || addresses.value[target.id]) return;
  try {
    const body = await consolePost<any>("/receive/address", { coin_id: coin.value.id, network_id: target.id });
    if (body.address?.network_id === target.id && typeof body.address.address === "string") {
      addresses.value = { ...addresses.value, [target.id]: body.address.address };
    }
    error.value = "";
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : "Could not show the address.";
  }
}

// The choice lives in the URL, so Home's Top up opens it and a reload keeps it.
function remember() {
  void router.replace({
    query: { ...(coinId.value ? { coin: coinId.value } : {}), ...(network.value ? { network: network.value.id } : {}) },
  });
}

function toggle() {
  open.value = !open.value;
  search.value = "";
  if (open.value) void nextTick(() => document.getElementById("receive-search")?.focus());
}

// A pick removes the list under the focused item, so focus goes back to the Coin button first.
function pick(id: string) {
  coinButton.value?.focus();
  if (id !== coinId.value) {
    coinId.value = id;
    wantedNetwork.value = null;
  }
  open.value = false;
  search.value = "";
  remember();
}

function chooseNetwork(id: string) {
  wantedNetwork.value = id;
  remember();
}

function outside(event: MouseEvent) {
  if (open.value && coinBox.value && !coinBox.value.contains(event.target as Node)) open.value = false;
}
function escape(event: KeyboardEvent) {
  if (event.key === "Escape" && open.value) {
    open.value = false;
    coinButton.value?.focus();
  }
}

watch(shown, async (address) => {
  qr.value = address
    ? await QRCode.toDataURL(address, { margin: 2, width: 168, color: { dark: "#0B1015", light: "#E9EEF4" } })
    : "";
});
watch(network, () => {
  void reveal();
});

onMounted(async () => {
  document.addEventListener("click", outside);
  document.addEventListener("keydown", escape);
  if (!canReceive.value) return;
  loading.value = true;
  try {
    const body = await read("/receive/options");
    networks.value = Array.isArray(body.networks) ? body.networks : [];
    const chosen = preselected(coins.value, networks.value, route.query);
    coinId.value = chosen.coin;
    wantedNetwork.value = chosen.network;
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : "Could not read where to send.";
  } finally {
    loading.value = false;
  }
  if (can(core.adminUser, "withdrawals:list")) {
    read("/overview/attention").then(
      (body) => {
        shortfalls.value = Array.isArray(body.shortfalls) ? body.shortfalls : [];
        payouts.value = Array.isArray(body.withdrawals) ? body.withdrawals : [];
      },
      () => {
        /* the waiting payout line is a hint; the address stands without it */
      },
    );
  }
});
onBeforeUnmount(() => {
  document.removeEventListener("click", outside);
  document.removeEventListener("keydown", escape);
});
</script>
