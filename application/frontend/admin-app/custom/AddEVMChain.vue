<template>
  <!-- AdminForth's modal trigger wrapper is w-full; inside an inline-flex it shrinks back to the button. -->
  <span v-if="mayConfigure" class="inline-flex">
  <Dialog class="fiatless-stage-dialog w-[600px] max-w-[calc(100vw-32px)]" header="Add EVM chain" :buttons="dialogButtons">
    <template #trigger>
      <Button class="h-8" @click="openDialog" icon="flowbite:plus-solid">Add EVM chain</Button>
    </template>

    <div class="space-y-4">
      <p class="text-[13px] text-consoleTextDim">Takes effect after a backend restart.</p>
      <p v-if="registryError" role="alert" class="rounded border border-pillNegativeEdge p-3 text-sm text-consoleNegative">
        {{ registryError }}
      </p>
      <div>
        <label class="block mb-1 text-sm font-medium text-consoleTextDim">Chain</label>
        <Select class="w-full" v-model="selectedChainId" :options="chainOptions" @update:modelValue="onChainSelected" placeholder="Select a chain" />
      </div>

      <div v-if="selectedChain" class="space-y-3">
        <div>
          <label class="block mb-1 text-xs font-medium text-consoleTextDim">Signer profile ID<InfoTip text="Profile IDs from the backend configuration. No secrets are sent." /></label>
          <Input type="text" fullWidth v-model="signerProfile" placeholder="evm-hot-a" />
        </div>
        <div>
          <label class="block mb-1 text-xs font-medium text-consoleTextDim">Node profile ID</label>
          <Input type="text" fullWidth v-model="nodeProfile" placeholder="polygon-node" />
        </div>
        <div>
          <label class="block mb-1 text-xs font-medium text-consoleTextDim">Indexer profile ID</label>
          <Input type="text" fullWidth v-model="indexerProfile" placeholder="polygon-indexer" />
        </div>
        <div>
          <label class="block mb-1 text-xs font-medium text-consoleTextDim">Coin type (SLIP-44)<InfoTip text="The treasury is derived at this coin type and fixed at restart. EVM default: 60." /></label>
          <Input type="number" fullWidth v-model="slip44" />
        </div>
        <p v-if="!isV1NativeAssetSupported" class="text-xs text-consoleNegative">
          Native asset must have {{ REQUIRED_NATIVE_DECIMALS }} decimals (registry: {{ selectedNativeDecimals }}).
        </p>
      </div>

      <p
        v-if="result"
        role="alert"
        class="rounded border p-3 text-sm"
        :class="result.ok
          ? 'border-pillPositiveEdge text-consolePositive text-consolePositive'
          : 'border-pillNegativeEdge text-consoleNegative text-consoleNegative'"
      >
        {{ result.message }}
      </p>
    </div>
  </Dialog>
  </span>
</template>

<script setup lang="ts">
import { ref, computed } from 'vue';
import { useCoreStore } from '@/stores/core';
import { Select, Input, Dialog, Button } from '@/afcl';
import { can } from './can';
import InfoTip from './InfoTip.vue';
import { serverListingNote } from './addToken';
import { runtimeModeMeta } from './deploymentMode';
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
const registryError = ref('');
const result = ref<{ ok: boolean; message: string } | null>(null);
const saving = ref(false);

const selectedChain = computed(() => availableChains.value.find((c) => c.chain_id === selectedChainId.value));

const chainOptions = computed(() =>
  availableChains.value.map((c) => ({ label: `${c.name} (${c.chain_id})`, value: c.chain_id })),
);

const selectedNativeDecimals = computed(() => nativeDecimalsOf(selectedChain.value));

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
  result.value = null;
}

async function openDialog() {
  registryError.value = '';
  result.value = null;
  try {
    const res = await fetch('/admin/api/blockchains/evm/available');
    const data = (await res.json().catch(() => null)) as { chains?: RegistryChain[]; error?: unknown } | null;
    if (!res.ok) throw new Error(typeof data?.error === 'string' ? data.error : `HTTP ${res.status}`);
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
