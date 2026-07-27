<template>
  <div class="w-full">
    <!-- Loading -->
    <div v-if="loading" class="space-y-4">
      <div class="h-36 rounded-2xl bg-gray-100 dark:bg-gray-800 animate-pulse"></div>
      <div class="grid grid-cols-2 gap-3 sm:grid-cols-3 lg:grid-cols-6">
        <div v-for="i in 6" :key="i" class="h-24 rounded-xl bg-gray-100 dark:bg-gray-800 animate-pulse"></div>
      </div>
      <div class="h-80 rounded-2xl bg-gray-100 dark:bg-gray-800 animate-pulse"></div>
    </div>

    <!-- Error -->
    <div
      v-else-if="error"
      class="flex items-center gap-3 rounded-xl border border-rose-200 bg-rose-50 px-4 py-3 text-rose-700 dark:border-rose-900/50 dark:bg-rose-950/40 dark:text-rose-300"
    >
      <svg class="h-5 w-5 shrink-0" viewBox="0 0 20 20" fill="currentColor"><path fill-rule="evenodd" d="M10 18a8 8 0 100-16 8 8 0 000 16zM8.28 7.22a.75.75 0 00-1.06 1.06L8.94 10l-1.72 1.72a.75.75 0 101.06 1.06L10 11.06l1.72 1.72a.75.75 0 101.06-1.06L11.06 10l1.72-1.72a.75.75 0 00-1.06-1.06L10 8.94 8.28 7.22z" clip-rule="evenodd" /></svg>
      <span>{{ error }}</span>
    </div>

    <template v-else-if="data">
      <!-- ===== Header ===== -->
      <div
        class="relative overflow-hidden rounded-2xl border border-gray-200 bg-white p-5 shadow-sm dark:border-gray-700 dark:bg-gray-900"
      >
        <div
          class="pointer-events-none absolute -right-16 -top-16 h-48 w-48 rounded-full opacity-20 blur-2xl"
          :class="statusGlow"
        ></div>

        <div class="relative flex flex-wrap items-start justify-between gap-4">
          <div class="flex items-center gap-4">
            <div
              class="flex h-14 w-14 shrink-0 items-center justify-center overflow-hidden rounded-2xl bg-gray-50 ring-1 ring-gray-200 dark:bg-gray-800 dark:ring-gray-700"
            >
              <img v-if="token?.logoUrl" :src="token.logoUrl" :alt="token.symbol" class="h-9 w-9 object-contain" />
              <span v-else class="text-lg font-bold text-gray-500 dark:text-gray-300">{{ (token?.symbol || '?').charAt(0) }}</span>
            </div>
            <div class="min-w-0">
              <div class="flex flex-wrap items-center gap-2">
                <h2 class="text-xl font-bold text-gray-900 dark:text-white">
                  Sweeping {{ token?.symbol || 'tokens' }}
                </h2>
                <span
                  v-if="blockchain"
                  class="inline-flex items-center gap-1.5 rounded-full bg-gray-100 px-2.5 py-0.5 text-xs font-medium text-gray-600 dark:bg-gray-800 dark:text-gray-300"
                >
                  <img v-if="blockchain.logoUrl" :src="blockchain.logoUrl" class="h-3.5 w-3.5 object-contain" :alt="blockchain.name" />
                  {{ blockchain.name }}<span v-if="blockchain.network" class="opacity-60">· {{ blockchain.network }}</span>
                </span>
              </div>
              <p class="mt-0.5 text-sm text-gray-500 dark:text-gray-400">
                {{ token?.name }}<span v-if="token?.type"> · {{ token.type }}</span>
              </p>
            </div>
          </div>

          <div class="flex flex-col items-end gap-2">
            <span
              class="inline-flex items-center gap-1.5 rounded-full px-3 py-1 text-xs font-semibold uppercase tracking-wide"
              :class="statusBadge"
            >
              <span class="h-1.5 w-1.5 rounded-full" :class="[statusDot, data.session.status === 'RUNNING' ? 'animate-ping-slow' : '']"></span>
              {{ data.session.status }}
            </span>
            <button
              class="inline-flex items-center gap-1.5 rounded-lg px-2.5 py-1 text-xs font-medium text-gray-500 transition hover:bg-gray-100 hover:text-gray-700 dark:text-gray-400 dark:hover:bg-gray-800 dark:hover:text-gray-200"
              @click="fetchData"
            >
              <svg class="h-3.5 w-3.5" :class="{ 'animate-spin': loading }" viewBox="0 0 20 20" fill="currentColor"><path fill-rule="evenodd" d="M15.312 11.424a5.5 5.5 0 01-9.201 2.466l-.312-.311h2.433a.75.75 0 000-1.5H3.989a.75.75 0 00-.75.75v4.242a.75.75 0 001.5 0v-2.43l.31.31a7 7 0 0011.712-3.138.75.75 0 00-1.449-.39zm1.23-3.723a.75.75 0 00.219-.53V2.929a.75.75 0 00-1.5 0V5.36l-.31-.31A7 7 0 003.239 8.188a.75.75 0 101.448.389A5.5 5.5 0 0113.89 6.11l.311.311h-2.432a.75.75 0 000 1.5h4.243a.75.75 0 00.53-.22z" clip-rule="evenodd" /></svg>
              Refresh
            </button>
          </div>
        </div>

        <!-- meta row -->
        <div class="relative mt-5 grid grid-cols-1 gap-x-6 gap-y-3 border-t border-gray-100 pt-4 text-sm dark:border-gray-800 sm:grid-cols-2 lg:grid-cols-3">
          <div>
            <div class="text-xs uppercase tracking-wide text-gray-400 dark:text-gray-500">Destination · Main wallet</div>
            <button
              v-if="data.session.mainWallet"
              class="group mt-0.5 inline-flex max-w-full items-center gap-1.5 font-mono text-gray-800 hover:text-blue-600 dark:text-gray-200 dark:hover:text-blue-400"
              :title="data.session.mainWallet"
              @click="copy(data.session.mainWallet)"
            >
              <span class="truncate">{{ shorten(data.session.mainWallet, 10, 8) }}</span>
              <svg class="h-3.5 w-3.5 shrink-0 opacity-0 transition group-hover:opacity-100" viewBox="0 0 20 20" fill="currentColor"><path d="M7 3.5A1.5 1.5 0 018.5 2h3.879a1.5 1.5 0 011.06.44l3.122 3.12A1.5 1.5 0 0117 6.622V12.5a1.5 1.5 0 01-1.5 1.5h-1v-3.379a3 3 0 00-.879-2.121L10.5 5.379A3 3 0 008.379 4.5H7v-1z" /><path d="M4.5 6A1.5 1.5 0 003 7.5v9A1.5 1.5 0 004.5 18h7a1.5 1.5 0 001.5-1.5v-5.879a1.5 1.5 0 00-.44-1.06L9.44 6.439A1.5 1.5 0 008.378 6H4.5z" /></svg>
            </button>
            <div v-else class="mt-0.5 text-gray-400 dark:text-gray-500">—</div>
          </div>
          <div>
            <div class="text-xs uppercase tracking-wide text-gray-400 dark:text-gray-500">Min amount threshold</div>
            <div class="mt-0.5 font-medium text-gray-800 dark:text-gray-200">{{ data.session.minAmountThreshold }} <span class="text-gray-400">{{ token?.symbol }}</span></div>
          </div>
          <div>
            <div class="text-xs uppercase tracking-wide text-gray-400 dark:text-gray-500">Started</div>
            <div class="mt-0.5 font-medium text-gray-800 dark:text-gray-200" :title="data.session.createdAt || ''">{{ fmtDate(data.session.createdAt) }}</div>
          </div>
        </div>
      </div>

      <!-- ===== Stat tiles ===== -->
      <div class="mt-4 grid grid-cols-2 gap-3 sm:grid-cols-3 lg:grid-cols-6">
        <div class="col-span-2 rounded-xl border border-emerald-200 bg-gradient-to-br from-emerald-50 to-white p-4 dark:border-emerald-900/40 dark:from-emerald-950/40 dark:to-gray-900 sm:col-span-1 lg:col-span-2">
          <div class="text-xs font-medium uppercase tracking-wide text-emerald-700/70 dark:text-emerald-400/70">Total swept</div>
          <div class="mt-1 flex items-baseline gap-1.5">
            <span class="text-2xl font-bold text-emerald-700 dark:text-emerald-300">{{ totals.sweptAmount }}</span>
            <span class="text-sm font-semibold text-emerald-600/70 dark:text-emerald-400/60">{{ token?.symbol }}</span>
          </div>
        </div>
        <div :class="tileClass"><div :class="tileLabel">Successful</div><div class="mt-1 text-2xl font-bold text-gray-900 dark:text-white">{{ totals.successCount }}</div></div>
        <div :class="tileClass"><div :class="tileLabel">Failed</div><div class="mt-1 text-2xl font-bold" :class="totals.failedCount ? 'text-rose-600 dark:text-rose-400' : 'text-gray-900 dark:text-white'">{{ totals.failedCount }}</div></div>
        <div :class="tileClass"><div :class="tileLabel">Network fees</div><div class="mt-1 text-2xl font-bold text-gray-900 dark:text-white">{{ totals.totalFees }}</div></div>
        <div :class="tileClass"><div :class="tileLabel">Source wallets</div><div class="mt-1 text-2xl font-bold text-gray-900 dark:text-white">{{ totals.distinctSources }}<span class="text-base font-normal text-gray-400">/{{ totals.derivedWalletCount }}</span></div></div>
      </div>

      <!-- ===== Failed attempts callout ===== -->
      <div
        v-if="failedFlows.length"
        class="mt-4 overflow-hidden rounded-xl border border-rose-200 bg-rose-50/70 dark:border-rose-900/50 dark:bg-rose-950/30"
      >
        <div class="flex items-center gap-2 border-b border-rose-200/70 px-4 py-2.5 dark:border-rose-900/40">
          <svg class="h-4 w-4 text-rose-500" viewBox="0 0 20 20" fill="currentColor"><path fill-rule="evenodd" d="M8.485 2.495c.673-1.167 2.357-1.167 3.03 0l6.28 10.875c.673 1.167-.17 2.625-1.516 2.625H3.72c-1.347 0-2.189-1.458-1.515-2.625L8.485 2.495zM10 5a.75.75 0 01.75.75v3.5a.75.75 0 01-1.5 0v-3.5A.75.75 0 0110 5zm0 9a1 1 0 100-2 1 1 0 000 2z" clip-rule="evenodd" /></svg>
          <span class="text-sm font-semibold text-rose-700 dark:text-rose-300">
            {{ failedFlows.length }} failed transfer{{ failedFlows.length > 1 ? "s" : "" }}
          </span>
        </div>
        <ul class="divide-y divide-rose-200/60 dark:divide-rose-900/30">
          <li v-for="(f, i) in failedFlows" :key="i" class="flex flex-wrap items-center gap-x-3 gap-y-1.5 px-4 py-2.5 text-sm">
            <button class="font-mono text-rose-800 hover:underline dark:text-rose-200" :title="f.sourceAddress || ''" @click="copy(f.sourceAddress)">{{ shorten(f.sourceAddress) }}</button>
            <span class="text-rose-600/90 dark:text-rose-300/80">{{ f.errorMessage || "Failed" }}</span>
            <span
              v-if="isGasFailure(f.errorMessage)"
              class="ml-auto inline-flex items-center gap-1.5 rounded-full bg-amber-100 px-2.5 py-0.5 text-xs font-medium text-amber-800 dark:bg-amber-950/50 dark:text-amber-200"
              :title="`This wallet holds ${token?.symbol || 'tokens'} but has no native ${nativeSymbol || 'coin'} to pay the network fee. Fund it with ${nativeSymbol || 'native coin'} (gas) and re-run the sweep.`"
            >
              <svg class="h-3.5 w-3.5" viewBox="0 0 20 20" fill="currentColor"><path d="M3 3.75A1.75 1.75 0 014.75 2h6.5A1.75 1.75 0 0113 3.75V9h.5A2.5 2.5 0 0116 11.5v3a1.5 1.5 0 003 0V8.06a2 2 0 01-1-1.732V5.5a.5.5 0 00-.5-.5H17V3.5a.5.5 0 00-1 0V5h-.5a.5.5 0 000 1H17v.328A3.5 3.5 0 0014.5 9.5v5a.5.5 0 01-1 0v-3a1.5 1.5 0 00-1.5-1.5H13V3.75A1.75 1.75 0 0011.25 2h-6.5A1.75 1.75 0 003 3.75V17h-.25a.75.75 0 000 1.5h10.5a.75.75 0 000-1.5H13V3.75z" /></svg>
              Needs native {{ nativeSymbol || "gas" }} for fees
            </span>
          </li>
        </ul>
      </div>

      <!-- ===== Flow panel ===== -->
      <div class="mt-4 overflow-hidden rounded-2xl border border-gray-200 bg-white shadow-sm dark:border-gray-700 dark:bg-gray-900">
        <div class="flex flex-wrap items-center justify-between gap-3 border-b border-gray-100 px-5 py-3.5 dark:border-gray-800">
          <div class="flex items-center gap-2">
            <h3 class="text-base font-semibold text-gray-900 dark:text-white">Money flow</h3>
            <span class="rounded-full bg-gray-100 px-2 py-0.5 text-xs font-medium text-gray-500 dark:bg-gray-800 dark:text-gray-400">{{ totals.totalCount }} {{ totals.totalCount === 1 ? 'transfer' : 'transfers' }}</span>
          </div>

          <!-- segmented toggle -->
          <div class="inline-flex rounded-lg bg-gray-100 p-1 dark:bg-gray-800">
            <button
              v-for="opt in views"
              :key="opt.key"
              class="inline-flex items-center gap-1.5 rounded-md px-3 py-1.5 text-sm font-medium transition"
              :class="view === opt.key
                ? 'bg-white text-gray-900 shadow-sm dark:bg-gray-700 dark:text-white'
                : 'text-gray-500 hover:text-gray-700 dark:text-gray-400 dark:hover:text-gray-200'"
              @click="view = opt.key"
            >
              <span v-html="opt.icon" class="h-4 w-4"></span>
              {{ opt.label }}
            </button>
          </div>
        </div>

        <!-- empty -->
        <div v-if="!flows.length" class="flex flex-col items-center justify-center gap-2 px-6 py-16 text-center">
          <svg class="h-10 w-10 text-gray-300 dark:text-gray-600" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5"><path stroke-linecap="round" stroke-linejoin="round" d="M3 7.5 12 12m0 0 9-4.5M12 12v9M3.27 6.96 12 12l8.73-5.04M12 3 3.27 6.96 12 12l8.73-5.04L12 3Z" /></svg>
          <p class="text-sm font-medium text-gray-500 dark:text-gray-400">No transfers recorded in this session yet.</p>
        </div>

        <!-- ===== GRAPH VIEW ===== -->
        <div v-else-if="view === 'graph'" class="p-4">
          <div class="mb-3 flex flex-wrap items-center gap-x-5 gap-y-1.5 px-1 text-xs text-gray-500 dark:text-gray-400">
            <span class="inline-flex items-center gap-1.5"><span class="h-2.5 w-4 rounded-full bg-emerald-500"></span> Successful sweep</span>
            <span class="inline-flex items-center gap-1.5"><span class="h-2.5 w-4 rounded-full bg-rose-500"></span> Failed attempt</span>
            <span class="opacity-70">Line thickness ∝ amount · hover a line for details</span>
          </div>
          <div class="max-h-[640px] overflow-y-auto">
            <svg :viewBox="`0 0 ${graph.W} ${graph.H}`" width="100%" :height="graph.H" class="select-none">
              <defs>
                <linearGradient id="afFlowOk" x1="0" y1="0" x2="1" y2="0">
                  <stop offset="0%" stop-color="#34d399" stop-opacity="0.55" />
                  <stop offset="100%" stop-color="#10b981" stop-opacity="0.9" />
                </linearGradient>
                <linearGradient id="afFlowBad" x1="0" y1="0" x2="1" y2="0">
                  <stop offset="0%" stop-color="#fb7185" stop-opacity="0.5" />
                  <stop offset="100%" stop-color="#f43f5e" stop-opacity="0.85" />
                </linearGradient>
              </defs>

              <!-- edges -->
              <g>
                <g
                  v-for="(e, i) in graph.edges"
                  :key="'e' + i"
                  :class="{ 'cursor-pointer': e.explorerUrl }"
                  @click="e.explorerUrl && openUrl(e.explorerUrl)"
                >
                  <title>{{ e.title }}</title>
                  <path :d="e.d" fill="none" :stroke="e.failed ? 'url(#afFlowBad)' : 'url(#afFlowOk)'" :stroke-width="e.width" stroke-linecap="butt" class="transition-opacity" :class="hovered === null || hovered === i ? 'opacity-100' : 'opacity-25'" @mouseenter="hovered = i" @mouseleave="hovered = null" />
                  <path v-if="!e.failed" :d="e.d" fill="none" stroke="#ffffff" :stroke-width="Math.max(1.5, e.width * 0.22)" stroke-linecap="butt" class="af-flow-line pointer-events-none" :class="hovered === null || hovered === i ? 'opacity-70' : 'opacity-0'" />
                </g>
              </g>

              <!-- source nodes -->
              <g
                v-for="(n, i) in graph.sourceNodes"
                :key="'s' + n.key"
                :class="{ 'cursor-pointer': n.explorerUrl }"
                @mouseenter="hovered = n.edgeIndex"
                @mouseleave="hovered = null"
                @click="n.explorerUrl ? openUrl(n.explorerUrl) : (n.addr && copy(n.addr))"
              >
                <title>{{ n.title }}</title>
                <rect :x="n.x" :y="n.y" :width="n.w" :height="n.h" rx="9"
                  class="fill-white stroke-gray-200 dark:fill-gray-800 dark:stroke-gray-700" stroke-width="1" />
                <circle :cx="n.x + 16" :cy="n.cy" r="4" :class="n.failed ? 'fill-rose-500' : 'fill-emerald-500'" />
                <text :x="n.x + 30" :y="n.cy - 4" class="fill-gray-800 dark:fill-gray-100" font-size="12.5" font-weight="600" font-family="ui-monospace, monospace">{{ n.label }}</text>
                <text :x="n.x + 30" :y="n.cy + 12" class="fill-gray-400 dark:fill-gray-500" font-size="10.5">{{ n.sub }}</text>
                <text :x="n.x + n.w - 12" :y="n.cy + 4" text-anchor="end" :class="n.failed ? 'fill-rose-500' : 'fill-emerald-600 dark:fill-emerald-400'" font-size="12" font-weight="700">{{ n.amountLabel }}</text>
              </g>

              <!-- destination node -->
              <g>
                <title>{{ graph.dest.title }}</title>
                <rect :x="graph.dest.x" :y="graph.dest.y" :width="graph.dest.w" :height="graph.dest.h" rx="12"
                  class="fill-blue-50 stroke-blue-300 dark:fill-blue-950/50 dark:stroke-blue-800" stroke-width="1.5" />
                <text :x="graph.dest.x + graph.dest.w / 2" :y="graph.dest.cy - 14" text-anchor="middle" class="fill-blue-700 dark:fill-blue-300" font-size="11" font-weight="700" letter-spacing="0.05em">MAIN WALLET</text>
                <text :x="graph.dest.x + graph.dest.w / 2" :y="graph.dest.cy + 4" text-anchor="middle" class="fill-gray-800 dark:fill-gray-100" font-size="12.5" font-weight="600" font-family="ui-monospace, monospace">{{ graph.dest.label }}</text>
                <text :x="graph.dest.x + graph.dest.w / 2" :y="graph.dest.cy + 24" text-anchor="middle" class="fill-emerald-600 dark:fill-emerald-400" font-size="13" font-weight="700">+{{ totals.sweptAmount }} {{ token?.symbol }}</text>
              </g>
            </svg>
          </div>
        </div>

        <!-- ===== TABLE VIEW ===== -->
        <div v-else class="overflow-x-auto">
          <table class="w-full text-left text-sm">
            <thead class="border-b border-gray-100 bg-gray-50/60 text-xs uppercase tracking-wide text-gray-500 dark:border-gray-800 dark:bg-gray-800/40 dark:text-gray-400">
              <tr>
                <th class="px-5 py-3 font-medium">Status</th>
                <th class="px-5 py-3 font-medium">Source</th>
                <th class="px-5 py-3 font-medium">Destination</th>
                <th class="px-5 py-3 text-right font-medium">Amount</th>
                <th class="px-5 py-3 text-right font-medium">Fee</th>
                <th class="px-5 py-3 font-medium">Transaction</th>
                <th class="px-5 py-3 font-medium">Time</th>
              </tr>
            </thead>
            <tbody class="divide-y divide-gray-100 dark:divide-gray-800">
              <tr v-for="(f, i) in flows" :key="i" class="transition hover:bg-gray-50 dark:hover:bg-gray-800/40">
                <td class="px-5 py-3">
                  <span v-if="f.failed" class="inline-flex items-center gap-1.5 rounded-full bg-rose-50 px-2 py-0.5 text-xs font-medium text-rose-600 dark:bg-rose-950/40 dark:text-rose-300" :title="f.errorMessage || 'Failed'">
                    <svg class="h-3.5 w-3.5" viewBox="0 0 20 20" fill="currentColor"><path fill-rule="evenodd" d="M10 18a8 8 0 100-16 8 8 0 000 16zM8.28 7.22a.75.75 0 00-1.06 1.06L8.94 10l-1.72 1.72a.75.75 0 101.06 1.06L10 11.06l1.72 1.72a.75.75 0 101.06-1.06L11.06 10l1.72-1.72a.75.75 0 00-1.06-1.06L10 8.94 8.28 7.22z" clip-rule="evenodd" /></svg>
                    Failed
                  </span>
                  <span v-else class="inline-flex items-center gap-1.5 rounded-full bg-emerald-50 px-2 py-0.5 text-xs font-medium text-emerald-600 dark:bg-emerald-950/40 dark:text-emerald-300">
                    <svg class="h-3.5 w-3.5" viewBox="0 0 20 20" fill="currentColor"><path fill-rule="evenodd" d="M10 18a8 8 0 100-16 8 8 0 000 16zm3.857-9.809a.75.75 0 00-1.214-.882l-3.483 4.79-1.88-1.88a.75.75 0 10-1.06 1.061l2.5 2.5a.75.75 0 001.137-.089l4-5.5z" clip-rule="evenodd" /></svg>
                    Success
                  </span>
                </td>
                <td class="px-5 py-3">
                  <button v-if="f.sourceKnown" class="group inline-flex items-center gap-1.5 font-mono text-gray-700 hover:text-blue-600 dark:text-gray-200 dark:hover:text-blue-400" :title="f.sourceAddress" @click="copy(f.sourceAddress)">
                    {{ shorten(f.sourceAddress) }}
                    <svg class="h-3 w-3 opacity-0 transition group-hover:opacity-100" viewBox="0 0 20 20" fill="currentColor"><path d="M7 3.5A1.5 1.5 0 018.5 2h3.879a1.5 1.5 0 011.06.44l3.122 3.12A1.5 1.5 0 0117 6.622V12.5a1.5 1.5 0 01-1.5 1.5h-1v-3.379a3 3 0 00-.879-2.121L10.5 5.379A3 3 0 008.379 4.5H7v-1z" /><path d="M4.5 6A1.5 1.5 0 003 7.5v9A1.5 1.5 0 004.5 18h7a1.5 1.5 0 001.5-1.5v-5.879a1.5 1.5 0 00-.44-1.06L9.44 6.439A1.5 1.5 0 008.378 6H4.5z" /></svg>
                  </button>
                  <span v-else class="inline-flex items-center gap-1 text-gray-400 dark:text-gray-500" title="EVM sweep — the source wallet is not recorded on capture (only the destination is)">
                    Not recorded
                    <svg class="h-3.5 w-3.5" viewBox="0 0 20 20" fill="currentColor"><path fill-rule="evenodd" d="M18 10a8 8 0 11-16 0 8 8 0 0116 0zM8.94 6.94a.75.75 0 11-1.061-1.061 3 3 0 112.871 5.026v.345a.75.75 0 01-1.5 0v-.5c0-.72.57-1.172 1.081-1.287A1.5 1.5 0 108.94 6.94zM10 15a1 1 0 100-2 1 1 0 000 2z" clip-rule="evenodd" /></svg>
                  </span>
                </td>
                <td class="px-5 py-3">
                  <span class="inline-flex items-center gap-1.5 text-gray-600 dark:text-gray-300">
                    <svg class="h-3.5 w-3.5 text-gray-400" viewBox="0 0 20 20" fill="currentColor"><path fill-rule="evenodd" d="M3 10a.75.75 0 01.75-.75h10.638L10.23 5.29a.75.75 0 111.04-1.08l5.5 5.25a.75.75 0 010 1.08l-5.5 5.25a.75.75 0 11-1.04-1.08l4.158-3.96H3.75A.75.75 0 013 10z" clip-rule="evenodd" /></svg>
                    <span class="font-mono">{{ f.destinationAddress ? shorten(f.destinationAddress) : 'main' }}</span>
                  </span>
                </td>
                <td class="px-5 py-3 text-right font-semibold" :class="f.failed ? 'text-gray-400 dark:text-gray-500' : 'text-gray-900 dark:text-white'">
                  {{ f.amount }} <span class="text-xs font-normal text-gray-400">{{ token?.symbol }}</span>
                </td>
                <td class="px-5 py-3 text-right text-gray-500 dark:text-gray-400">{{ f.fee }}</td>
                <td class="px-5 py-3">
                  <span v-if="!f.txId" class="text-gray-300 dark:text-gray-600">—</span>
                  <span v-else class="inline-flex items-center gap-1.5">
                    <button class="font-mono text-gray-600 hover:text-blue-600 dark:text-gray-300 dark:hover:text-blue-400" :title="f.txId" @click="copy(f.txId)">{{ shorten(f.txId) }}</button>
                    <a v-if="f.explorerUrl" :href="f.explorerUrl" target="_blank" rel="noopener" class="text-gray-400 hover:text-blue-600 dark:hover:text-blue-400" title="Open in explorer">
                      <svg class="h-3.5 w-3.5" viewBox="0 0 20 20" fill="currentColor"><path d="M11 3a1 1 0 100 2h2.586l-6.293 6.293a1 1 0 101.414 1.414L15 6.414V9a1 1 0 102 0V4a1 1 0 00-1-1h-5z" /><path d="M5 5a2 2 0 00-2 2v8a2 2 0 002 2h8a2 2 0 002-2v-3a1 1 0 10-2 0v3H5V7h3a1 1 0 000-2H5z" /></svg>
                    </a>
                  </span>
                </td>
                <td class="px-5 py-3 whitespace-nowrap text-gray-500 dark:text-gray-400" :title="f.createdAt || ''">{{ fmtDate(f.createdAt) }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </template>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, watch } from "vue";
import { callAdminForthApi } from "@/utils";
import { useAdminforth } from "@/adminforth";
import { addExactDecimals } from "./exactDecimal";

const props = defineProps(["record", "resource", "adminUser", "meta"]);
const { alert } = useAdminforth();

const loading = ref(true);
const error = ref<string | null>(null);
const data = ref<any>(null);
const view = ref<"table" | "graph">("graph");
const hovered = ref<number | null>(null);

const views = [
  { key: "table" as const, label: "Table", icon: '<svg viewBox="0 0 20 20" fill="currentColor"><path d="M3 4.5A1.5 1.5 0 014.5 3h11A1.5 1.5 0 0117 4.5V7H3V4.5zM3 8.5h6V12H3V8.5zm0 5h6V17H4.5A1.5 1.5 0 013 15.5v-2zm7.5 3.5H15.5A1.5 1.5 0 0017 15.5v-2h-6.5V17zm6.5-5H10.5V8.5H17V12z"/></svg>' },
  { key: "graph" as const, label: "Graph", icon: '<svg viewBox="0 0 20 20" fill="currentColor"><path d="M5 6a2 2 0 11-4 0 2 2 0 014 0zM5 14a2 2 0 11-4 0 2 2 0 014 0zM19 10a2 2 0 11-4 0 2 2 0 014 0z"/><path stroke="currentColor" stroke-width="1.4" d="M4.5 6.5l11 3.5M4.5 13.5l11-3.5"/></svg>' },
];

const token = computed(() => data.value?.session?.token);
const blockchain = computed(() => data.value?.session?.blockchain);
const totals = computed(() => data.value?.totals ?? {});
const flows = computed<any[]>(() => data.value?.flows ?? []);
const nativeSymbol = computed(() => blockchain.value?.symbol || "");

// A sweep can fail for many reasons; the most common (and the one worth calling
// out) is the source wallet lacking native coin to pay the transaction fee.
function isGasFailure(msg?: string | null): boolean {
  if (!msg) return false;
  const m = msg.toLowerCase();
  return m.includes("gas") || m.includes("native") || m.includes("trx for") || m.includes("fee");
}
const failedFlows = computed<any[]>(() => flows.value.filter((f) => f.failed));

const tileClass = "rounded-xl border border-gray-200 bg-white p-4 dark:border-gray-700 dark:bg-gray-900";
const tileLabel = "text-xs font-medium uppercase tracking-wide text-gray-400 dark:text-gray-500";

const statusBadge = computed(() => {
  switch (data.value?.session?.status) {
    case "COMPLETED": return "bg-emerald-100 text-emerald-700 dark:bg-emerald-950/50 dark:text-emerald-300";
    case "RUNNING": return "bg-blue-100 text-blue-700 dark:bg-blue-950/50 dark:text-blue-300";
    case "PENDING": return "bg-amber-100 text-amber-700 dark:bg-amber-950/50 dark:text-amber-300";
    case "FAILED": return "bg-rose-100 text-rose-700 dark:bg-rose-950/50 dark:text-rose-300";
    case "CANCELLED": return "bg-gray-200 text-gray-600 dark:bg-gray-800 dark:text-gray-400";
    default: return "bg-gray-100 text-gray-600 dark:bg-gray-800 dark:text-gray-300";
  }
});
const statusDot = computed(() => {
  switch (data.value?.session?.status) {
    case "COMPLETED": return "bg-emerald-500";
    case "RUNNING": return "bg-blue-500";
    case "PENDING": return "bg-amber-500";
    case "FAILED": return "bg-rose-500";
    default: return "bg-gray-400";
  }
});
const statusGlow = computed(() => {
  switch (data.value?.session?.status) {
    case "COMPLETED": return "bg-emerald-400";
    case "RUNNING": return "bg-blue-400";
    case "PENDING": return "bg-amber-400";
    case "FAILED": return "bg-rose-400";
    default: return "bg-gray-300";
  }
});

function shorten(addr?: string | null, head = 6, tail = 4): string {
  if (!addr) return "—";
  if (addr.length <= head + tail + 1) return addr;
  return `${addr.slice(0, head)}…${addr.slice(-tail)}`;
}

function fmtDate(iso?: string | null): string {
  if (!iso) return "—";
  const d = new Date(iso);
  if (isNaN(d.getTime())) return String(iso);
  return d.toLocaleString(undefined, { year: "numeric", month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
}

async function copy(text?: string | null) {
  if (!text) return;
  try {
    await navigator.clipboard.writeText(text);
    alert({ message: "Copied to clipboard", variant: "success" });
  } catch {
    alert({ message: "Could not copy", variant: "danger" });
  }
}

function openUrl(url?: string | null) {
  if (url) window.open(url, "_blank", "noopener");
}

// ===== Graph layout (hand-rolled SVG Sankey: sources -> main wallet) =====
const graph = computed(() => {
  const W = 820;
  const LX = 20, SW = 300;
  const DW = 250, DX = W - 20 - DW;
  const PT = 20, NH = 48, G = 14;

  const sym = token.value?.symbol ?? "";
  const list = flows.value;

  // Group flows into source nodes (by address when known, else one node per tx).
  const groups = new Map<string, { key: string; addr: string | null; flows: any[] }>();
  list.forEach((f, idx) => {
    const key = f.sourceKnown ? `addr:${f.sourceAddress}` : `tx:${f.transactionId || idx}`;
    if (!groups.has(key)) groups.set(key, { key, addr: f.sourceAddress, flows: [] });
    groups.get(key)!.flows.push(f);
  });
  const groupArr = Array.from(groups.values());
  const N = groupArr.length;

  const H = Math.max(PT * 2 + N * NH + Math.max(N - 1, 0) * G, 220);
  const maxAmount = Math.max(...list.map((f) => (f.failed ? 0 : f.amountWeight || 0)), 0);

  // The destination is a tall "reservoir" bar spanning the full height, so edges
  // arrive almost horizontally and never bunch together or spill over the node.
  const destTop = PT;
  const destH = H - 2 * PT;
  const destCy = H / 2;
  const dest = {
    x: DX, y: destTop, w: DW, h: destH, cy: destCy,
    label: shorten(data.value?.session?.mainWallet, 10, 8),
    title: `Main wallet${data.value?.session?.mainWallet ? `: ${data.value.session.mainWallet}` : " (unknown)"}\nTotal received: ${totals.value.sweptAmount} ${sym}`,
  };

  const sourceNodes: any[] = [];
  const edges: any[] = [];

  groupArr.forEach((g, i) => {
    const y = PT + i * (NH + G);
    const cy = y + NH / 2;
    const amountWeight = g.flows.reduce((sum, flow) => sum + (flow.failed ? 0 : flow.amountWeight || 0), 0);
    const amount = g.flows.reduce(
      (sum, flow) => addExactDecimals(sum, flow.failed ? "0" : flow.amount || "0"),
      "0",
    );
    const anyFailed = g.flows.some((f) => f.failed);
    const anySuccess = g.flows.some((f) => !f.failed);
    const failed = anyFailed && !anySuccess;
    const rep = g.flows[0];
    const label = g.addr ? shorten(g.addr, 10, 8) : "Source not recorded";
    const gas = failed && isGasFailure(rep.errorMessage);
    const sub = failed
      ? (gas ? `⛽ no native ${nativeSymbol.value || "gas"} for fees` : "failed attempt")
      : `${g.flows.length} transfer${g.flows.length > 1 ? "s" : ""}`;

    const explorerUrl = g.flows.find((f) => f.explorerUrl)?.explorerUrl ?? null;
    const title = [
      g.addr ? `Source: ${g.addr}` : "Source address not recorded (EVM success — only the destination is captured on-chain)",
      `${failed ? "Failed" : "Swept"}: ${amount} ${sym}`,
      rep.fee && rep.fee !== "0" ? `Fee: ${rep.fee}` : null,
      rep.errorMessage ? `Reason: ${rep.errorMessage}` : null,
    ].filter(Boolean).join("\n");

    sourceNodes.push({
      key: g.key, x: LX, y, w: SW, cy, h: NH, addr: g.addr,
      label, sub, failed, gas, explorerUrl, title, edgeIndex: i,
      amountLabel: failed ? "" : `+${amount}`,
    });

    // Edge arrives near-horizontally at the tall destination bar (clamped away
    // from its rounded corners) and stops exactly at its left edge — butt caps
    // (in the template) keep the stroke from spilling over the node.
    const anchorY = Math.min(Math.max(cy, destTop + 16), destTop + destH - 16);
    const x1 = LX + SW, y1 = cy, x2 = DX, y2 = anchorY;
    const cx = (x2 - x1) * 0.45;
    const width = maxAmount > 0 && !failed ? 3 + 13 * (amountWeight / maxAmount) : 3;
    edges.push({
      d: `M ${x1} ${y1} C ${x1 + cx} ${y1}, ${x2 - cx} ${y2}, ${x2} ${y2}`,
      width, failed, explorerUrl, title,
    });
  });

  return { W, H, sourceNodes, edges, dest };
});

async function fetchData() {
  const id = props.record?.id;
  if (!id) {
    error.value = "No session selected";
    loading.value = false;
    return;
  }
  loading.value = true;
  error.value = null;
  try {
    const res = await callAdminForthApi({
      path: `/sweeping_session_flow?id=${encodeURIComponent(id)}`,
      method: "GET",
    });
    if (!res || res.error) {
      error.value = res?.error || "Failed to load sweeping session";
    } else {
      data.value = res;
    }
  } catch (e: any) {
    error.value = e?.message || "Failed to load sweeping session";
  } finally {
    loading.value = false;
  }
}

onMounted(fetchData);
watch(() => props.record?.id, fetchData);
</script>

<style scoped>
.af-flow-line {
  stroke-dasharray: 3 9;
  animation: af-flow 0.9s linear infinite;
}
@keyframes af-flow {
  to {
    stroke-dashoffset: -24;
  }
}
.animate-ping-slow {
  animation: af-ping 1.6s cubic-bezier(0, 0, 0.2, 1) infinite;
}
@keyframes af-ping {
  0% { transform: scale(1); opacity: 1; }
  75%, 100% { transform: scale(2.2); opacity: 0; }
}
</style>
