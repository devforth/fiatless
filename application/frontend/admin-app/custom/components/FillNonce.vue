<template>
  <!-- An EVM payout that cannot land while a lower nonce of the treasury is empty. -->
  <ReasonDoor
    label="Fill empty nonce"
    title="Fill the treasury's empty nonce?"
    :path="`/withdrawals/${encodeURIComponent(gap.withdrawal_id)}/fill-nonce-gap`"
    :body="{ nonce }"
    :facts="[
      { k: gap.kind === 'gas_top_up' ? 'Waiting gas top-up' : 'Waiting payout', v: gap.withdrawal_id },
      { k: 'Its nonce', v: gap.nonce },
      { k: 'Treasury', v: gap.treasury },
    ]"
    :unready="nonce.trim() === ''"
    note="Look the treasury up on an explorer that is not your node: its next nonce must be this one. If you paid a customer by hand at this nonce and a reorg took that payment back, do not fill it, since that payment could never arrive, unless the payout's own transaction has paid the customer since: then that payment would pay a second time. Fiatless sends a transfer of nothing from the treasury to itself at it, and the treasury pays the fee. A sent transfer cannot be taken back."
    confirm="Fill nonce"
    done="Asked. Fiatless signs it once it reads the nonce still empty, and the payout lands behind it."
    @toggle="toggle"
  >
    <template #choice>
      <label class="block">
        <span class="s-muted mb-1 block">Empty nonce</span>
        <input v-model="nonce" class="s-field" type="text" inputmode="numeric" autocomplete="off" />
      </label>
    </template>
  </ReasonDoor>
</template>

<script setup lang="ts">
import { ref } from "vue";
import ReasonDoor from "./ReasonDoor.vue";
import type { NonceGap } from "../shared/consoleDoors";

const props = defineProps<{ gap: NonceGap }>();
const emit = defineEmits<{ (e: "toggle", open: boolean): void }>();
const nonce = ref("");
function toggle(open: boolean) {
  if (open) nonce.value = props.gap.empty_nonce ?? "";
  emit("toggle", open);
}
</script>
