<template>
  <!-- An item of the Networks page's Add menu: the item is the dialog's trigger. -->
  <span v-if="mayConfigure" class="block">
  <Dialog class="fiatless-stage-dialog w-[480px] max-w-[calc(100vw-32px)]" header="Add chain" :buttons="dialogButtons">
    <template #trigger>
      <button type="button" class="s-item" @click="openDialog">Add EVM chain</button>
    </template>

    <div class="space-y-4">
      <p v-if="registryError" role="alert" class="s-bad m-0">{{ registryError }}</p>
      <div>
        <label class="s-muted mb-1 block">Chain</label>
        <Select class="w-full" v-model="selectedChainId" :options="chainOptions" @update:modelValue="onChainSelected" placeholder="Select a chain" />
      </div>

      <template v-if="selectedChain">
        <div>
          <label class="s-muted mb-1 block">Signer profile</label>
          <Input type="text" fullWidth v-model="signerProfile" placeholder="evm-hot-a" />
        </div>
        <div>
          <label class="s-muted mb-1 block">Node profile</label>
          <Input type="text" fullWidth v-model="nodeProfile" placeholder="polygon-node" />
        </div>
        <div>
          <label class="s-muted mb-1 block">Indexer profile</label>
          <Input type="text" fullWidth v-model="indexerProfile" placeholder="polygon-indexer" />
        </div>
        <div>
          <label class="s-muted mb-1 block">Coin type</label>
          <Input type="number" fullWidth v-model="slip44" />
        </div>
        <!-- Its fee policy's first revision; the network's page changes it later. -->
        <div>
          <label class="s-muted mb-1 block">Max gas</label>
          <Input type="text" inputmode="numeric" fullWidth v-model="fees.gas" />
        </div>
        <div>
          <label class="s-muted mb-1 block">Max gas price, gwei</label>
          <Input type="text" inputmode="decimal" fullWidth v-model="fees.gwei" />
        </div>
        <div>
          <label class="s-muted mb-1 block">Max fee per payout, {{ nativeSymbol }}</label>
          <Input type="text" inputmode="decimal" fullWidth v-model="fees.total" />
        </div>
        <p v-if="!isV1NativeAssetSupported" class="s-bad m-0">
          Native asset must have {{ REQUIRED_NATIVE_DECIMALS }} decimals (registry: {{ selectedNativeDecimals }}).
        </p>
      </template>

      <p v-if="result" role="alert" class="m-0" :class="result.ok ? 's-good font-semibold' : 's-bad'">{{ result.message }}</p>
      <p class="s-muted m-0">Starts after the next restart</p>
    </div>
  </Dialog>
  </span>
</template>

<script setup lang="ts">
import { ref, computed } from 'vue';
import { useCoreStore } from '@/stores/core';
import { Select, Input, Dialog } from '@/afcl';
import { can } from './can';
import { serverListingNote } from './addToken';
import { runtimeModeMeta } from './deploymentMode';
import { errorMessageOf } from './withdrawalForm';
import { feeLimitsInput } from './feeLimits';
import {
  DEFAULT_EVM_SLIP44,
  REQUIRED_NATIVE_DECIMALS,
  buildCreateEVMChainPayload,
  describeStagingResult,
  nativeDecimalsOf,
  type RegistryChain,
} from './addEVMChain';

const props = defineProps<{ adminUser?: unknown }>();
const core = useCoreStore();

// The console route and the backend enforce the same key; this only decides rendering. Mainnet has no such route.
const mayConfigure = computed(() => !serverListingNote(runtimeModeMeta(core.config)) && can(props.adminUser, 'custom:blockchains.configure'));

const availableChains = ref<RegistryChain[]>([]);
const selectedChainId = ref<number | ''>('');
const signerProfile = ref('');
const nodeProfile = ref('');
const indexerProfile = ref('');
const slip44 = ref<number>(DEFAULT_EVM_SLIP44);
const fees = ref(feeLimitsInput(null));
const registryError = ref('');
const result = ref<{ ok: boolean; message: string } | null>(null);
const saving = ref(false);

const selectedChain = computed(() => availableChains.value.find((c) => c.chain_id === selectedChainId.value));

const chainOptions = computed(() =>
  availableChains.value.map((c) => ({ label: `${c.name} (${c.chain_id})`, value: c.chain_id })),
);

const selectedNativeDecimals = computed(() => nativeDecimalsOf(selectedChain.value));
const nativeSymbol = computed(() => selectedChain.value?.native_currency?.symbol || selectedChain.value?.chain || '');

const isV1NativeAssetSupported = computed(
  () => selectedNativeDecimals.value === null || selectedNativeDecimals.value === REQUIRED_NATIVE_DECIMALS,
);

const dialogButtons = computed(() =>
  result.value?.ok
    ? [{ label: 'Close', onclick: () => window.location.reload() }]
    : [
        {
          label: 'Cancel',
          onclick: (dialog: { hide: () => void }) => dialog.hide(),
          options: { variant: 'secondary', disabled: saving.value },
        },
        {
          label: 'Add chain',
          onclick: () => void saveBlockchain(),
          options: { disabled: !selectedChain.value || saving.value, loader: saving.value },
        },
      ],
);

function onChainSelected() {
  signerProfile.value = '';
  nodeProfile.value = '';
  indexerProfile.value = '';
  slip44.value = DEFAULT_EVM_SLIP44;
  fees.value = feeLimitsInput(null);
  result.value = null;
}

async function openDialog() {
  registryError.value = '';
  result.value = null;
  try {
    const res = await fetch('/admin/api/blockchains/evm/available');
    const data = (await res.json().catch(() => null)) as { chains?: RegistryChain[] } | null;
    if (!res.ok) throw new Error(errorMessageOf(data, res.status));
    availableChains.value = data?.chains ?? [];
  } catch (err) {
    registryError.value = `Could not load the chain registry (chainid.network): ${err instanceof Error ? err.message : String(err)}`;
  }
}

async function saveBlockchain() {
  const built = buildCreateEVMChainPayload(selectedChain.value, {
    signer_profile: signerProfile.value,
    node_profile: nodeProfile.value,
    indexer_profile: indexerProfile.value,
    slip44: slip44.value,
    fees: fees.value,
  });
  if ('error' in built) {
    result.value = { ok: false, message: built.error };
    return;
  }
  saving.value = true;
  try {
    const res = await fetch('/admin/api/blockchains', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(built.payload),
    });
    const body = await res.json().catch(() => null);
    result.value = describeStagingResult(res.status, body, built.payload.name);
  } catch (err) {
    result.value = {
      ok: false,
      message: `${built.payload.name} was not staged: ${err instanceof Error ? err.message : String(err)}`,
    };
  } finally {
    saving.value = false;
  }
}
</script>
