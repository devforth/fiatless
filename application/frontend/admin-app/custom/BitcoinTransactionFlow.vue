<template>
  <section v-if="showPanel" class="bitcoin-flow" aria-labelledby="bitcoin-flow-title" :aria-busy="loading">
    <header class="flow-header">
      <div>
        <h2 id="bitcoin-flow-title">Bitcoin transaction flow</h2>
        <p>All inputs and outputs<span v-if="data?.network"> · {{ data.network }}</span><span v-if="isWalletMovement">. Your wallet movement is listed below.</span></p>
      </div>
      <div v-if="available" class="flow-controls">
        <label>Amounts in
          <select v-model="unit" aria-label="Bitcoin amount unit"><option value="BTC">BTC</option><option value="sat">satoshis</option></select>
        </label>
        <button type="button" :aria-expanded="diagramVisible" aria-controls="bitcoin-flow-diagram" @click="diagramVisible = !diagramVisible">{{ diagramVisible ? 'Hide diagram' : 'Show diagram' }}</button>
      </div>
    </header>

    <p v-if="loading" class="flow-message" role="status">Loading inputs and outputs…</p>
    <div v-else-if="!available" class="flow-message">
      <p role="status">{{ error || data?.reason || 'Complete transaction data is unavailable.' }}</p>
      <button v-if="retryable && data?.retryable !== false" type="button" @click="load">Try again</button>
    </div>
    <template v-else>
      <div class="flow-totals">
        <div><span>{{ coinbase ? 'Input type' : 'Total inputs' }}</span><strong v-if="coinbase">Coinbase</strong><strong v-else>{{ data.inputs_visible ? amount(inputTotal) : 'Withheld' }} <small v-if="inputTotal !== null">{{ unit }}</small></strong></div>
        <div><span>Total outputs</span><strong>{{ data.outputs_visible ? amount(outputTotal) : 'Withheld' }} <small v-if="outputTotal !== null">{{ unit }}</small></strong></div>
        <div><span>Network fee</span><strong>{{ coinbase ? 'Not applicable' : !data.inputs_visible || !data.outputs_visible ? 'Withheld' : amount(fee) }} <small v-if="fee !== null">{{ unit }}</small></strong></div>
      </div>

      <figure v-show="diagramVisible" id="bitcoin-flow-diagram" class="flow-figure" :aria-label="diagramSummary">
        <div class="flow-diagram" aria-hidden="true">
          <div class="flow-nodes">
            <div v-for="(node, n) in inputPreview" :key="n" class="flow-node">
              <span class="flow-node-index">{{ node.entry ? `#${node.entry.index}` : '+' }}</span>
              <div><span>{{ node.entry ? entryLabel(node.entry, true) : `${node.count} more inputs` }}</span><strong>{{ node.entry?.coinbase ? 'Subsidy + collected fees' : `${amount(node.value_sats)}${node.value_sats !== null ? ` ${unit}` : ''}` }}</strong></div>
            </div>
            <span v-if="!data.inputs_visible" class="flow-withheld">Input details withheld</span>
          </div>
          <div class="flow-bridge">
            <svg viewBox="0 0 300 240" preserveAspectRatio="none" focusable="false">
              <path v-for="(_, n) in inputPreview" :key="`in-${n}`" :d="inputPath(n)" />
              <path v-for="(_, n) in outputPreview" :key="`out-${n}`" :d="outputPath(n)" />
              <path v-if="fee !== null && fee !== '0'" d="M150 134 C150 150 150 162 150 177" class="flow-fee-line" />
            </svg>
            <div class="flow-hub"><span class="bitcoin-mark">₿</span><span>Transaction</span></div>
            <span v-if="fee !== null && fee !== '0'" class="flow-fee-label">Network fee</span>
          </div>
          <div class="flow-nodes">
            <div v-for="(node, n) in outputPreview" :key="n" class="flow-node">
              <span class="flow-node-index">{{ node.entry ? `#${node.entry.index}` : '+' }}</span>
              <div><span>{{ node.entry ? entryLabel(node.entry, false) : `${node.count} more outputs` }}</span><strong>{{ `${amount(node.value_sats)}${node.value_sats !== null ? ` ${unit}` : ''}` }}</strong></div>
            </div>
            <span v-if="!data.outputs_visible" class="flow-withheld">Output details withheld</span>
          </div>
        </div>
        <div class="flow-compact" aria-hidden="true"><span>{{ data.inputs_visible ? data.inputs.length : '—' }} {{ data.inputs.length === 1 ? 'input' : 'inputs' }}</span><span class="compact-arrow">→ <b>₿</b> →</span><span>{{ data.outputs_visible ? data.outputs.length : '—' }} {{ data.outputs.length === 1 ? 'output' : 'outputs' }}</span></div>
        <figcaption>{{ coinbase ? 'A coinbase transaction pays the block subsidy and collected fees to its outputs.' : 'Inputs join one transaction, then split into outputs and the network fee.' }} Line widths do not represent amounts.</figcaption>
      </figure>

      <p v-if="missingPrevouts" class="flow-note">Some previous output values are unavailable. The input total and network fee cannot be calculated.</p>
      <p v-if="coinbase" class="flow-note">The block reward includes the subsidy and collected transaction fees. No previous outputs are spent.</p>

      <div class="flow-lists">
        <section v-for="side in sides" :key="side.key" :aria-labelledby="`bitcoin-${side.key}-title`" class="flow-list">
          <header><h3 :id="`bitcoin-${side.key}-title`">{{ side.title }} <span v-if="side.visible">{{ side.entries.length }}</span></h3><span>{{ side.key === 'inputs' ? coinbase ? 'Coinbase · no previous outputs spent' : 'Previous outputs spent' : 'New outputs created' }}</span></header>
          <p v-if="!side.visible" class="flow-message">{{ side.singular }} details are withheld by your permissions.</p>
          <ol v-else>
            <li v-for="entry in (expanded[side.key] ? side.entries : side.entries.slice(0, 6))" :key="entry.index" :aria-label="`${side.singular} ${entry.index}`">
              <div class="flow-entry-top"><span class="flow-entry-index">#{{ entry.index }}</span><span v-if="entry.coinbase" class="flow-kind">Coinbase</span><span v-else-if="entry.script_type === 'nulldata'" class="flow-kind">OP_RETURN</span><span v-else class="flow-kind">{{ side.singular }}</span><strong>{{ entry.coinbase ? 'Block reward' : amount(entry.value_sats) }} <small v-if="entry.value_sats !== null && !entry.coinbase">{{ unit }}</small></strong></div>
              <div class="flow-address">
                <code v-if="entry.address">{{ entry.address }}</code>
                <span v-else class="flow-note flow-data">{{ entry.coinbase ? 'Block subsidy + collected fees' : dataPreview(entry) || (entry.script_type === 'nulldata' ? 'Data output · no recipient address' : 'No address available') }}</span>
                <button v-if="entry.address" type="button" class="flow-copy" :aria-label="`Copy address for ${side.singular.toLowerCase()} ${entry.index}`" @click="copyAddress(entry.address, `${side.key}-${entry.index}`)">
                  <svg v-if="copied !== `${side.key}-${entry.index}`" viewBox="0 0 20 20" fill="none" stroke="currentColor" stroke-width="1.5" aria-hidden="true"><rect x="6" y="6" width="10" height="11" rx="2"/><path d="M4 13H3a1 1 0 0 1-1-1V3a1 1 0 0 1 1-1h8a1 1 0 0 1 1 1v1"/></svg>
                  <svg v-else viewBox="0 0 20 20" fill="none" stroke="currentColor" stroke-width="1.8" aria-hidden="true"><path d="m4 10 4 4 8-8"/></svg>
                </button>
              </div>
              <details v-if="entry.txid || entry.script_hex" class="flow-entry-details">
                <summary>{{ entry.txid ? 'Previous output' : opReturnText(entry.script_hex) ? 'Data and script' : 'Script details' }}</summary>
                <div v-if="entry.txid"><span>Transaction</span><a v-if="previousTxUrl(entry.txid)" :href="previousTxUrl(entry.txid)!" target="_blank" rel="noopener noreferrer">{{ entry.txid }}<span class="sr-only"> (opens in a new tab)</span></a><code v-else>{{ entry.txid }}</code><span>Output #{{ entry.vout }}</span></div>
                <div v-if="opReturnText(entry.script_hex)"><span>Text data</span><p class="flow-data">{{ opReturnText(entry.script_hex) }}</p></div>
                <div v-if="entry.script_hex"><span>{{ entry.script_type === 'nulldata' ? 'OP_RETURN script · hexadecimal' : 'Output script · hexadecimal' }}</span><code>{{ entry.script_hex }}</code></div>
              </details>
            </li>
          </ol>
          <button v-if="side.visible && side.entries.length > 6" type="button" class="flow-expand" :aria-expanded="expanded[side.key]" @click="expanded[side.key] = !expanded[side.key]">{{ expanded[side.key] ? `Show fewer ${side.key}` : `Show all ${side.entries.length} ${side.key} (${side.entries.length - 6} more)` }}</button>
        </section>
      </div>
      <footer class="flow-footer"><span>Source: Bitcoin node<span v-if="data.observed_at"> · Retrieved {{ formatConsoleDateTime(data.observed_at) }}</span></span><a v-if="explorerUrl" :href="explorerUrl" target="_blank" rel="noopener noreferrer">View in block explorer <span aria-hidden="true">↗</span><span class="sr-only"> (opens in a new tab)</span></a></footer>
    </template>
    <span class="sr-only" role="status">{{ copyStatus }}</span>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue';
import { type BitcoinFlow, type BitcoinFlowEntry, feeSatoshis, flowPreview, formatSatoshis, totalSatoshis, opReturnText } from './bitcoinFlow';
import { shortAddress } from './addressDisplay';
import { CONSOLE_BASE_URL } from './consoleUrl';
import { formatConsoleDateTime } from './consoleDate';
import { explorerTxUrl } from './explorerLink';

const props = defineProps<{ record?: Record<string, any> | null; resource?: { resourceId?: string } | null }>();
const data = ref<BitcoinFlow | null>(null);
const error = ref('');
const loading = ref(false);
const retryable = ref(true);
const unit = ref<'BTC' | 'sat'>('BTC');
const diagramVisible = ref(true);
const expanded = ref({ inputs: false, outputs: false });
const copied = ref('');
const copyStatus = ref('');
let request: AbortController | undefined;
let copyTimer: ReturnType<typeof setTimeout> | undefined;
const supportedHint = computed(() => props.record?._chain_code === 'bitcoin' || /^Bitcoin\b/i.test(String(props.record?.blockchain_id?.label ?? '')));
const showPanel = computed(() => Boolean(data.value?.supported || ((loading.value || error.value) && supportedHint.value)));
const available = computed(() => data.value?.status === 'available' && !loading.value && !error.value);
const isWalletMovement = computed(() => props.resource?.resourceId === 'wallet_transactions');
const inputs = computed(() => data.value?.inputs ?? []);
const outputs = computed(() => data.value?.outputs ?? []);
const coinbase = computed(() => inputs.value.some(entry => entry.coinbase));
const inputTotal = computed(() => totalSatoshis(inputs.value));
const outputTotal = computed(() => totalSatoshis(outputs.value));
const fee = computed(() => feeSatoshis(inputs.value, outputs.value));
const missingPrevouts = computed(() => !coinbase.value && inputs.value.some(entry => entry.value_sats === null));
const inputPreview = computed(() => flowPreview(inputs.value));
const outputPreview = computed(() => flowPreview(outputs.value));
const amount = (value: string | null) => formatSatoshis(value, unit.value);
const previousTxUrl = (hash: string) => explorerTxUrl(data.value?.explorer_url, hash, 'bitcoin');
const explorerUrl = computed(() => explorerTxUrl(data.value?.explorer_url, data.value?.tx_hash, 'bitcoin'));
const sides = computed(() => [
  { key: 'inputs' as const, title: 'Inputs', singular: 'Input', visible: data.value?.inputs_visible, entries: inputs.value },
  { key: 'outputs' as const, title: 'Outputs', singular: 'Output', visible: data.value?.outputs_visible, entries: outputs.value },
]);
const diagramSummary = computed(() => `Bitcoin flow: ${data.value?.inputs_visible ? `${inputs.value.length} inputs` : 'input details withheld'} join one transaction, creating ${data.value?.outputs_visible ? `${outputs.value.length} outputs` : 'outputs with details withheld'}. Exact amounts are in the lists below.`);
const inputPath = (n: number) => `M0 ${(n + .5) * 240 / inputPreview.value.length} C65 ${(n + .5) * 240 / inputPreview.value.length}, 65 120, 122 120`;
const outputPath = (n: number) => `M178 120 C235 120, 235 ${(n + .5) * 240 / outputPreview.value.length}, 300 ${(n + .5) * 240 / outputPreview.value.length}`;
function entryLabel(entry: BitcoinFlowEntry, input: boolean) {
  return entry.coinbase ? 'Coinbase' : entry.address ? shortAddress(entry.address) : entry.script_type === 'nulldata' ? 'OP_RETURN' : input ? 'Previous output' : 'Script output';
}
function dataPreview(entry: BitcoinFlowEntry) {
  const text = opReturnText(entry.script_hex);
  return text && text.length > 120 ? `${text.slice(0, 120)}…` : text;
}

async function load() {
  request?.abort();
  data.value = null;
  error.value = '';
  retryable.value = true;
  expanded.value = { inputs: false, outputs: false };
  if (!props.record?.id || !props.resource?.resourceId) { loading.value = false; return; }
  const controller = new AbortController();
  request = controller;
  loading.value = true;
  try {
    const response = await fetch(`${CONSOLE_BASE_URL}/api/transactions/${encodeURIComponent(props.resource.resourceId)}/${encodeURIComponent(props.record.id)}/bitcoin-flow`, { signal: AbortSignal.any([controller.signal, AbortSignal.timeout(30000)]) });
    const body = await response.json();
    if (controller.signal.aborted) return;
    if (!response.ok) {
      if ([401, 403, 404].includes(response.status)) {
        retryable.value = false;
        error.value = response.status === 401 ? 'Sign in again to view transaction details.' : response.status === 403 ? 'Your permissions do not allow these transaction details.' : 'Transaction details are not available on this deployment.';
        return;
      }
      throw new Error('Transaction data is unavailable');
    }
    data.value = { ...body, inputs: body.inputs ?? [], outputs: body.outputs ?? [] };
  } catch {
    if (!controller.signal.aborted) error.value = 'Complete transaction data is unavailable. Try again in a moment.';
  } finally {
    if (!controller.signal.aborted) loading.value = false;
  }
}
async function copyAddress(address: string, key: string) {
  clearTimeout(copyTimer);
  try {
    await navigator.clipboard.writeText(address);
    copied.value = key;
    copyStatus.value = 'Address copied.';
    copyTimer = setTimeout(() => { copied.value = ''; copyStatus.value = ''; }, 2500);
  } catch { copyStatus.value = 'Select the address to copy it manually.'; }
}
watch(() => [props.resource?.resourceId, props.record?.id], load, { immediate: true });
onBeforeUnmount(() => { request?.abort(); clearTimeout(copyTimer); });
</script>

<style scoped>
.bitcoin-flow { --flow-text:#E9EEF4; --flow-dim:#9AA7B4; --flow-surface:#151C23; --flow-raised:#1C242D; --flow-line:#2C3742; --flow-link:#6BA6FF; color:var(--flow-text); background:var(--flow-surface); border:1px solid var(--flow-line); border-radius:12px; overflow:hidden; min-width:0; font-size:14px; line-height:1.5; }
.flow-header { display:flex; justify-content:space-between; align-items:flex-start; gap:20px; padding:22px 24px 20px; }
h2 { font-size:18px; line-height:1.4; font-weight:600; letter-spacing:-.015em; margin:0 0 5px; scroll-margin-top:80px; }
.flow-header p,.flow-note { color:var(--flow-dim); font-size:13px; margin:0; }
.flow-controls { display:flex; align-items:center; gap:12px; flex-shrink:0; }
.flow-controls label { display:flex; align-items:center; gap:8px; color:var(--flow-dim); font-size:13px; }
button,select { background:transparent; color:var(--flow-text); border:1px solid var(--flow-line); border-radius:6px; min-height:36px; padding:6px 10px; font:inherit; font-size:13px; cursor:pointer; }
select { background:var(--flow-raised); }
button:hover { background:var(--flow-raised); }
:is(button,select,summary,a):focus-visible { outline:2px solid var(--flow-link); outline-offset:3px; }
.flow-totals { display:grid; grid-template-columns:repeat(3,minmax(0,1fr)); margin:0 24px; padding:18px 0; border-top:1px solid var(--flow-line); border-bottom:1px solid var(--flow-line); gap:20px; }
.flow-totals>div { min-width:0; }
.flow-totals span { display:block; color:var(--flow-dim); font-size:13px; margin-bottom:5px; }
.flow-totals strong { font-size:18px; font-weight:500; font-variant-numeric:tabular-nums; letter-spacing:-.025em; overflow-wrap:anywhere; }
small { font-size:12px; font-weight:400; color:var(--flow-dim); letter-spacing:0; }
.flow-figure { margin:0; padding:10px 24px 20px; }
.flow-diagram { display:grid; grid-template-columns:minmax(0,1fr) minmax(160px,.85fr) minmax(0,1fr); }
.flow-nodes { height:240px; display:flex; flex-direction:column; justify-content:space-around; min-width:0; }
.flow-node { display:flex; align-items:center; gap:10px; min-width:0; }
.flow-node>div { min-width:0; }
.flow-nodes:first-child .flow-node { flex-direction:row-reverse; text-align:right; padding-right:12px; }
.flow-node-index { width:28px; flex-shrink:0; color:var(--flow-dim); font-size:12px; }
.flow-node div>span { display:block; color:var(--flow-dim); font-family:ui-monospace,SFMono-Regular,Consolas,monospace; font-size:12px; overflow-wrap:anywhere; }
.flow-node strong { font-size:13px; font-weight:500; font-variant-numeric:tabular-nums; overflow-wrap:anywhere; }
.flow-bridge { position:relative; min-width:0; height:240px; }
.flow-bridge svg { width:100%; height:100%; overflow:visible; }
.flow-bridge path { fill:none; stroke:#F7931A; stroke-opacity:.62; stroke-width:3; vector-effect:non-scaling-stroke; }
.flow-bridge .flow-fee-line { stroke:var(--flow-dim); stroke-width:1.5; stroke-dasharray:3 3; }
.flow-hub { position:absolute; top:86px; left:50%; transform:translateX(-50%); display:flex; flex-direction:column; align-items:center; gap:5px; font-size:12px; background:var(--flow-surface); padding:0 8px; }
.bitcoin-mark { display:grid; place-items:center; width:44px; height:44px; border:1px solid #F7931A; border-radius:50%; font-size:27px; color:#F7931A; background:var(--flow-raised); }
.flow-fee-label { position:absolute; top:184px; width:100%; text-align:center; font-size:12px; color:var(--flow-dim); }
figcaption { color:var(--flow-dim); font-size:12px; max-width:75ch; line-height:1.6; }
.flow-compact { display:none; }
.flow-withheld { font-size:13px; color:var(--flow-dim); }
.bitcoin-flow> .flow-note { margin:0 24px 20px; }
.flow-lists { display:grid; grid-template-columns:repeat(2,minmax(0,1fr)); border-top:1px solid var(--flow-line); }
.flow-list { min-width:0; }
.flow-list+.flow-list { border-left:1px solid var(--flow-line); }
.flow-list>header { padding:18px 24px 14px; border-bottom:1px solid var(--flow-line); }
h3 { font-size:15px; font-weight:600; margin:0 0 3px; }
h3 span { display:inline-block; margin-left:6px; padding:0 7px; background:var(--flow-raised); border-radius:5px; font-size:12px; font-weight:500; color:var(--flow-dim); }
.flow-list>header>span { font-size:12px; color:var(--flow-dim); }
ol { list-style:none; padding:0; margin:0; }
li { padding:16px 24px; border-bottom:1px solid var(--flow-line); }
.flow-entry-top { display:flex; flex-wrap:wrap; align-items:baseline; gap:6px; }
.flow-entry-index { color:var(--flow-dim); font-family:ui-monospace,SFMono-Regular,Consolas,monospace; font-size:12px; }
.flow-kind { color:var(--flow-dim); font-size:12px; }
.flow-entry-top strong { margin-left:auto; font-size:14px; font-weight:500; font-variant-numeric:tabular-nums; overflow-wrap:anywhere; }
.flow-address { display:flex; align-items:flex-start; gap:8px; margin-top:8px; }
.flow-address code { min-width:0; flex:1; font-size:13px; line-height:1.7; overflow-wrap:anywhere; user-select:text; }
.flow-copy { border:0; padding:6px; width:30px; min-height:30px; flex-shrink:0; color:var(--flow-dim); margin-top:-3px; }
.flow-copy svg { width:18px; height:18px; }
.flow-entry-details { margin-top:8px; font-size:12px; }
summary { cursor:pointer; color:var(--flow-dim); width:fit-content; padding:5px 0; min-height:28px; }
summary:hover { color:var(--flow-text); }
.flow-entry-details div { display:flex; flex-direction:column; gap:6px; margin-top:6px; }
.flow-entry-details span { color:var(--flow-dim); }
.flow-data { white-space:pre-wrap; overflow-wrap:anywhere; user-select:text; }
.flow-entry-details :is(code,a) { overflow-wrap:anywhere; user-select:text; font-size:12px; }
a { color:var(--flow-link); text-decoration:none; }
a:hover { text-decoration:underline; }
.flow-expand { margin:14px 24px; }
.flow-footer { display:flex; flex-wrap:wrap; align-items:center; justify-content:space-between; gap:10px; padding:16px 24px; color:var(--flow-dim); font-size:12px; border-top:1px solid var(--flow-line); }
.flow-message { margin:0; padding:24px; color:var(--flow-dim); }
.flow-message button { margin-top:12px; }
@media(max-width:1100px) { .flow-header { flex-direction:column; gap:14px; } .flow-controls { flex-wrap:wrap; } }
@media(max-width:900px) { .flow-lists { grid-template-columns:minmax(0,1fr); } .flow-list+.flow-list { border-left:0; border-top:1px solid var(--flow-line); } .flow-diagram { grid-template-columns:minmax(0,1fr) minmax(110px,.75fr) minmax(0,1fr); } }
@media(max-width:600px) {
  .flow-header { padding:18px 16px; } .flow-controls { gap:8px; width:100%; justify-content:space-between; }
  button,select { min-height:44px; } .flow-controls label { gap:6px; }
  .flow-totals { margin:0 16px; grid-template-columns:minmax(0,1fr); gap:14px; padding:16px 0; }
  .flow-totals>div { display:flex; flex-wrap:wrap; align-items:baseline; justify-content:space-between; gap:6px; }
  .flow-totals span { margin:0; } .flow-totals strong { font-size:16px; }
  .flow-figure { padding:20px 16px; } .flow-diagram { display:none; }
  .flow-compact { display:flex; justify-content:space-between; align-items:center; gap:8px; margin-bottom:16px; font-size:14px; }
  .compact-arrow { color:var(--flow-dim); white-space:nowrap; } .compact-arrow b { color:#F7931A; font-size:22px; font-weight:500; padding:0 6px; }
  .flow-list>header { padding:16px; } li { padding:16px; } .flow-copy { min-width:44px; min-height:44px; display:grid; place-items:center; margin-top:-9px; }
  summary { min-height:40px; padding:10px 0; } .flow-expand { margin:12px 16px; max-width:calc(100% - 32px); text-align:left; }
  .flow-footer { padding:16px; } .bitcoin-flow> .flow-note { margin:0 16px 16px; }
}
:global(html:not(.dark)) .bitcoin-flow { --flow-text:#111A22; --flow-dim:#44525F; --flow-surface:#FFFFFF; --flow-raised:#F2F5F8; --flow-line:#C6CFD9; --flow-link:#1A56DB; }
@media(prefers-contrast:more) { .bitcoin-flow { --flow-dim:var(--flow-text); --flow-line:var(--flow-text); } }
</style>
