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
    note="Look the treasury up on an explorer that is not your node: its next nonce must be this one. Fiatless sends a transfer of nothing from the treasury to itself at it, and the treasury pays the fee. A sent transfer cannot be taken back."
    confirm="Fill nonce"
    done="Asked. Fiatless signs it once it reads the nonce still empty, and the payout lands behind it."
    @done="emit('done')"
    @refused="emit('refused')"
    @toggle="(open) => open && (nonce = gap.empty_nonce ?? '')"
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

defineProps<{ gap: NonceGap }>();
// refused: the payout or its nonce may have changed.
const emit = defineEmits<{ (e: "done"): void; (e: "refused"): void }>();
const nonce = ref("");
</script>
