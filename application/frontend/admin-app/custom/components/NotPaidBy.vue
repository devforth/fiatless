<template>
  <!-- What looks like this payout, or may still arrive: each is ticked before the payout ends as not paid. -->
  <div v-if="heldBy.length">
    <p class="s-warn m-0 max-w-prose">
      The chain shows a transfer of exactly this payout. If it was for this payout,
      {{
        can(core.adminUser, END_PAYOUT_DOOR)
          ? "press “This transaction paid it” instead, or leave the payout as it is if it is confirmed."
          : `do not go on: ${ASK_TO_END} to confirm it with this transaction.`
      }}
    </p>
    <label v-for="hash in heldBy" :key="hash" class="flex min-h-[44px] items-center gap-2.5">
      <input v-model="otherwise" type="checkbox" :value="hash" class="h-5 w-5 flex-none" />
      <span
        >Transaction <span :title="hash">{{ shortAddress(hash) }}</span> paid something else</span
      >
    </label>
  </div>
  <div v-if="mayLand.length">
    <p class="s-warn m-0 max-w-prose">
      An earlier payout of this amount to this address may still arrive. If you also pay by hand, the customer may be
      paid twice.
    </p>
    <label v-for="hash in mayLand" :key="hash" class="flex min-h-[44px] items-center gap-2.5">
      <input v-model="otherwise" type="checkbox" :value="hash" class="h-5 w-5 flex-none" />
      <span
        >Transaction <span :title="hash">{{ shortAddress(hash) }}</span> has not paid this payout</span
      >
    </label>
  </div>
</template>

<script setup lang="ts">
import { useCoreStore } from "@/stores/core";
import { shortAddress } from "../shared/addressDisplay";
import { can } from "../shared/can";
import { ASK_TO_END, END_PAYOUT_DOOR } from "../shared/consoleDoors";

const core = useCoreStore();
defineProps<{ heldBy: string[]; mayLand: string[] }>();
const otherwise = defineModel<string[]>({ required: true });
</script>
