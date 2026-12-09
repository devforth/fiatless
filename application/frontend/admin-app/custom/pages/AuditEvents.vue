<template>
  <main class="console-page" :aria-busy="loading ? 'true' : 'false'">
    <LiveUpdates :topics="['audit']" @change="load" />
    <PageHeader title="Audit log">
      <template v-if="mayRead" #actions>
        <button
          type="button"
          class="s-btn"
          :class="{ 'audit-wait': !total }"
          :aria-disabled="total && !exporting ? 'false' : 'true'"
          @click="exportCsv"
        >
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
            <path :d="exported ? ICONS.check : ICONS.save" />
          </svg>
          Export
        </button>
      </template>
    </PageHeader>
    <div class="console-stack">
      <p class="sr-only" role="status">{{ live }}</p>

      <section v-if="!mayRead" aria-labelledby="audit-deny" class="audit-deny">
        <svg
          width="20"
          height="20"
          viewBox="0 0 24 24"
          fill="none"
          stroke="#9AA7B4"
          stroke-width="2"
          stroke-linecap="round"
          stroke-linejoin="round"
          aria-hidden="true"
          class="flex-none"
        >
          <path :d="ICONS.lock" />
        </svg>
        <h2 id="audit-deny" class="audit-deny-title">No access</h2>
        <p class="m-0 s-muted">Ask an admin for access</p>
      </section>

      <section v-else aria-label="Audit log" class="s-card">
        <div role="group" aria-label="Filters" class="audit-filters">
          <label for="audit-q" class="sr-only">Search the audit log</label>
          <input
            id="audit-q"
            v-model="search"
            class="s-field audit-search"
            type="search"
            placeholder="Search"
            autocomplete="off"
            spellcheck="false"
          />
          <label for="audit-who" class="sr-only">Who</label>
          <select id="audit-who" v-model="filters.who" class="audit-pick">
            <option value="">Anyone</option>
            <option value="people">People</option>
            <option value="automation">Automation</option>
            <option v-for="actor in actors" :key="actor" :value="actor">{{ actor }}</option>
          </select>
          <label for="audit-what" class="sr-only">Action</label>
          <select id="audit-what" v-model="filters.what" class="audit-pick">
            <option value="">Any action</option>
            <option v-for="(group, id) in ACTION_GROUPS" :key="id" :value="id">{{ group.label }}</option>
          </select>
          <label for="audit-when" class="sr-only">Time</label>
          <select id="audit-when" v-model="filters.when" class="audit-pick">
            <option v-for="option in WHEN" :key="option.id" :value="option.id">{{ option.label }}</option>
          </select>
          <span v-if="filters.when === 'custom'" class="audit-days">
            <label for="audit-from" class="sr-only">From</label>
            <input
              id="audit-from"
              v-model="filters.from"
              class="s-field audit-day"
              type="date"
              :max="filters.to || today"
            />
            <span aria-hidden="true" class="s-muted">to</span>
            <label for="audit-to" class="sr-only">To</label>
            <input
              id="audit-to"
              v-model="filters.to"
              class="s-field audit-day"
              type="date"
              :min="filters.from || undefined"
              :max="today"
            />
          </span>
          <button v-if="filtered" type="button" class="audit-text" @click="clearFilters">Clear</button>
        </div>

        <div class="audit-scroll">
          <div role="table" aria-label="Audit log" class="audit-table">
            <div role="rowgroup">
              <div role="row" class="audit-grid audit-head">
                <span role="columnheader">Time</span>
                <span role="columnheader">Who</span>
                <span role="columnheader">Action</span>
                <span role="columnheader">Subject</span>
                <span aria-hidden="true"></span>
              </div>
            </div>
            <div role="rowgroup">
              <div v-for="row in rows" :key="row.id" role="row" class="audit-grid audit-row">
                <span role="cell" class="audit-when s-muted" :title="row.stamp">{{ row.ago }}</span>
                <span role="cell" class="audit-who audit-clip" :class="{ 's-muted': !row.person }">{{ row.who }}</span>
                <span role="cell" class="audit-act">
                  <button
                    type="button"
                    class="audit-go"
                    :class="row.tone && `s-${row.tone}`"
                    aria-haspopup="dialog"
                    @click="open(row)"
                  >
                    <template v-if="row.tone">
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
                        <path :d="TONE_ICONS[row.tone]" />
                      </svg>
                      <span class="sr-only">{{ TONE_WORDS[row.tone] }}</span>
                    </template>
                    <span class="audit-clip">{{ row.action }}</span>
                  </button>
                </span>
                <span role="cell" class="audit-subject audit-clip">{{ row.subject }}</span>
                <svg
                  width="16"
                  height="16"
                  viewBox="0 0 24 24"
                  fill="none"
                  stroke="#9AA7B4"
                  stroke-width="2"
                  stroke-linecap="round"
                  stroke-linejoin="round"
                  aria-hidden="true"
                  class="audit-chev"
                >
                  <path :d="ICONS.chevron" />
                </svg>
              </div>
            </div>
          </div>
        </div>

        <div v-if="error" role="alert" class="audit-empty">
          <span class="s-bad">Audit events could not be read</span>
          <button type="button" class="s-btn" @click="load">Try again</button>
        </div>
        <p v-else-if="loaded && !total" role="status" class="audit-none s-muted">No events found</p>
        <p v-else-if="!loaded" role="status" class="audit-none s-muted">Loading…</p>

        <div v-if="total" class="audit-foot">
          <p role="status" class="m-0 s-muted s-num">{{ range }}</p>
          <div class="flex gap-2">
            <button
              type="button"
              class="s-btn audit-page"
              aria-label="Newer events"
              :disabled="page === 0"
              @click="go(-1)"
            >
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
                <path :d="ICONS.back" />
              </svg>
            </button>
            <button
              type="button"
              class="s-btn audit-page"
              aria-label="Older events"
              :disabled="(page + 1) * PAGE >= total"
              @click="go(1)"
            >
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
                <path :d="ICONS.chevron" />
              </svg>
            </button>
          </div>
        </div>
      </section>
    </div>

    <Teleport to="body">
      <dialog ref="sheet" class="audit-sheet" aria-labelledby="audit-event-h" closedby="any" @close="shown = null">
        <template v-if="shown">
          <div class="sheet-head">
            <h2 id="audit-event-h" class="sheet-title">Event</h2>
            <button type="button" class="s-icon-btn sheet-x" aria-label="Close event" @click="sheet?.close()">
              <svg
                width="20"
                height="20"
                viewBox="0 0 24 24"
                fill="none"
                stroke="currentColor"
                stroke-width="2"
                stroke-linecap="round"
                stroke-linejoin="round"
                aria-hidden="true"
              >
                <path :d="ICONS.x" />
              </svg>
            </button>
          </div>
          <p class="sheet-big" :class="shown.tone && `s-${shown.tone}`">
            <template v-if="shown.tone">
              <svg
                width="20"
                height="20"
                viewBox="0 0 24 24"
                fill="none"
                stroke="currentColor"
                stroke-width="2"
                stroke-linecap="round"
                stroke-linejoin="round"
                aria-hidden="true"
                class="flex-none"
              >
                <path :d="TONE_ICONS[shown.tone]" />
              </svg>
              <span class="sr-only">{{ TONE_WORDS[shown.tone] }}</span>
            </template>
            <span class="min-w-0">{{ shown.action }}</span>
          </p>
          <dl class="sheet-facts">
            <div v-for="fact in facts" :key="fact.k">
              <dt class="s-muted">{{ fact.k }}</dt>
              <dd>
                <RouterLink v-if="fact.to" :to="fact.to" class="s-link">
                  {{ fact.v }}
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
                    <path :d="ICONS.chevron" />
                  </svg>
                </RouterLink>
                <span v-else :class="fact.quiet ? 's-muted' : 'font-semibold'">{{ fact.v }}</span>
              </dd>
            </div>
          </dl>
          <section aria-labelledby="audit-changes-h" class="sheet-changes">
            <h3 id="audit-changes-h" class="sheet-h3">Changes</h3>
            <div v-if="changes.length" role="table" aria-labelledby="audit-changes-h">
              <div role="row" class="sheet-chg sheet-chg-head">
                <span role="columnheader"><span class="sr-only">Field</span></span>
                <span role="columnheader">Before</span>
                <span role="columnheader">After</span>
              </div>
              <div v-for="change in changes" :key="change.field" role="row" class="sheet-chg sheet-chg-row">
                <span role="rowheader" class="s-muted">{{ change.field }}</span>
                <span role="cell" class="s-muted">{{ change.before }}</span>
                <span role="cell" class="font-semibold">{{ change.after }}</span>
              </div>
            </div>
            <p v-else class="sheet-quiet s-muted">{{ quiet }}</p>
          </section>
          <div class="sheet-more">
            <h3 class="sheet-h3 m-0">
              <button
                type="button"
                class="s-row sheet-more-row"
                :aria-expanded="more ? 'true' : 'false'"
                aria-controls="audit-event-more"
                @click="more = !more"
              >
                <span>Details</span>
                <svg
                  width="16"
                  height="16"
                  viewBox="0 0 24 24"
                  fill="none"
                  stroke="#9AA7B4"
                  stroke-width="2"
                  stroke-linecap="round"
                  stroke-linejoin="round"
                  aria-hidden="true"
                  class="flex-none"
                >
                  <path :d="more ? ICONS.up : ICONS.down" />
                </svg>
              </button>
            </h3>
            <dl v-if="more" id="audit-event-more" class="sheet-facts sheet-details">
              <div v-for="entry in metadata" :key="entry.k">
                <dt class="s-muted">{{ entry.k }}</dt>
                <dd class="font-semibold sheet-value">{{ entry.v }}</dd>
              </div>
              <div>
                <dt class="s-muted">Action code</dt>
                <dd><CopyValue :value="shown.code" :shown="shown.code" what="action code" /></dd>
              </div>
              <div>
                <dt class="s-muted">Event ID</dt>
                <dd><CopyValue :value="shown.id" :shown="shortId(shown.id)" what="event ID" /></dd>
              </div>
            </dl>
          </div>
        </template>
      </dialog>
    </Teleport>
  </main>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { callAdminForthApi } from "@/utils";
import { useCoreStore } from "@/stores/core";
import { can } from "../shared/can";
import { networkTitle } from "../shared/chainHue";
import { formatConsoleDateTime } from "../shared/consoleDate";
import { agoText } from "../shared/homeBalances";
import { roleTitle } from "../lib/users";
import {
  ACTION_GROUPS,
  EXPORT_LIMIT,
  actionLabel,
  actionTone,
  auditCsv,
  auditFilters,
  changeRows,
  payloadAccess,
  subjectOf,
  whoOf,
  type AuditFilters,
  type AuditRow,
} from "../shared/auditEvents";
import CopyValue from "../components/CopyValue.vue";
import LiveUpdates from "../components/LiveUpdates.vue";
import PageHeader from "../components/PageHeader.vue";

const ICONS = {
  lock: "M7 11V8a5 5 0 0 1 10 0v3M5 11h14v10H5z",
  save: "M12 4v11M7 10l5 5 5-5M5 20h14",
  check: "M5 12.5l4.5 4.5L19 7.5",
  chevron: "M9.5 6l6 6-6 6",
  back: "M14.5 6l-6 6 6 6",
  down: "M6 9.5l6 6 6-6",
  up: "M6 14.5l6-6 6 6",
  x: "M6 6l12 12M18 6 6 18",
};
const TONE_ICONS = {
  warn: "M12 3.8 2.8 19.5h18.4zM12 9.8v4.6M12 17v.2",
  bad: "M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM9 9l6 6M15 9l-6 6",
  good: ICONS.check,
};
const TONE_WORDS = { warn: "Warning: ", bad: "Failure: ", good: "Resolved: " };
const WHEN = [
  { id: "any", label: "Any time" },
  { id: "today", label: "Today" },
  { id: "7", label: "Past 7 days" },
  { id: "30", label: "Past 30 days" },
  { id: "custom", label: "Custom" },
];
const PAGE = 10;

const core = useCoreStore();
const viewer = computed(() => core.adminUser);
const mayRead = computed(() => can(viewer.value, "audit_events:list"));

const blank = (): AuditFilters => ({ find: "", who: "", what: "", when: "any", from: "", to: "" });
const filters = ref(blank());
const search = ref("");
const page = ref(0);
const records = ref<AuditRow[]>([]);
const total = ref(0);
const loaded = ref(false);
const loading = ref(false);
const error = ref(false);
const live = ref("");
const exporting = ref(false);
const exported = ref(false);
const actors = ref<string[]>([]);
const names = ref(new Map<string, string>());
const roleTitles = ref(new Map<string, string>());
const now = ref(Date.now());

const pad = (n: number) => String(n).padStart(2, "0");
const localDate = (at: Date) => `${at.getFullYear()}-${pad(at.getMonth() + 1)}-${pad(at.getDate())}`;
const today = localDate(new Date());
const shortId = (id: string) => (id.length <= 13 ? id : `${id.slice(0, 6)}…${id.slice(-6)}`);
const filtered = computed(() => JSON.stringify(filters.value) !== JSON.stringify(blank()));
const range = computed(
  () => `${page.value * PAGE + 1}–${Math.min((page.value + 1) * PAGE, total.value)} of ${total.value}`,
);

type EventRow = {
  id: string;
  code: string;
  at: string;
  stamp: string;
  ago: string;
  who: string;
  person: boolean;
  action: string;
  tone: "warn" | "bad" | "good" | "";
  subject: string;
  record: AuditRow;
};
// Roles are named by their own titles, whenever those arrive.
const subjectNames = computed(() => {
  const known = new Map(names.value);
  for (const [role, title] of roleTitles.value)
    for (const type of ["admin_role", "role"]) known.set(`${type}:${role}`, title);
  return known;
});
const rows = computed<EventRow[]>(() =>
  records.value.map((record) => {
    const who = whoOf(record);
    const at = String(record.occurred_at ?? "");
    return {
      id: String(record.id),
      code: String(record.action ?? ""),
      at,
      stamp: formatConsoleDateTime(at),
      ago: agoText(at, now.value) || "—",
      who: who.name,
      person: who.person,
      action: actionLabel(record.action),
      tone: actionTone(record.action),
      subject: subjectOf(record, subjectNames.value),
      record,
    };
  }),
);

const query = (offset: number, limit: number, extra: object[] = []) =>
  callAdminForthApi({
    path: "/get_resource_data",
    method: "POST",
    body: {
      source: "list",
      resourceId: "audit_events",
      filters: [...auditFilters(filters.value), ...extra],
      sort: [
        { field: "occurred_at", direction: "desc" },
        { field: "id", direction: "desc" },
      ],
      limit,
      offset,
    },
  });

// A newer read wins: an answer that arrives after a later request started is dropped.
let latest = 0;
async function load() {
  if (!mayRead.value) return;
  const mine = ++latest;
  loading.value = true;
  try {
    const answer = await query(page.value * PAGE, PAGE);
    if (mine !== latest) return;
    if (!answer || answer.error || !Array.isArray(answer.data)) throw new Error(answer?.error || "unreadable");
    now.value = Date.now();
    records.value = answer.data;
    total.value = typeof answer.total === "number" ? answer.total : answer.data.length;
    error.value = false;
    actors.value = [
      ...new Set([
        ...actors.value,
        ...answer.data.filter((row: AuditRow) => whoOf(row).person).map((row: AuditRow) => String(row.actor_id)),
      ]),
    ].sort();
    // A live refresh shrank the list under this page: show its last page instead.
    if (page.value > 0 && page.value * PAGE >= total.value) {
      page.value = Math.max(0, Math.ceil(total.value / PAGE) - 1);
      return;
    }
    void nameSubjects(answer.data);
  } catch {
    if (mine === latest) error.value = true;
  } finally {
    if (mine === latest) {
      loading.value = false;
      loaded.value = true;
    }
  }
}
function go(step: number) {
  page.value += step;
}
function clearFilters() {
  search.value = "";
  filters.value = blank();
}

let typing: ReturnType<typeof setTimeout> | undefined;
watch(search, (text) => {
  clearTimeout(typing);
  typing = setTimeout(() => {
    filters.value = { ...filters.value, find: text };
  }, 300);
});
watch(
  filters,
  () => {
    exported.value = false;
    if (page.value === 0) void load();
    else page.value = 0;
  },
  { deep: true },
);
watch(page, () => void load());

// Each kind of subject is named from a list the viewer may read; anything else stays a short id.
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const NAMERS: {
  types: string[];
  key: string;
  resourceId: string;
  field: string;
  uuid: boolean;
  name: (row: Record<string, unknown>) => string;
}[] = [
  {
    types: ["admin_user", "user"],
    key: "admin_users:list",
    resourceId: "admin_users",
    field: "id",
    uuid: true,
    name: (row) => String(row.email ?? ""),
  },
  {
    types: ["withdrawal"],
    key: "withdrawals:list",
    resourceId: "withdrawals",
    field: "id",
    uuid: true,
    name: (row) => String(row.external_id ?? ""),
  },
  {
    types: ["blockchain"],
    key: "blockchains:list",
    resourceId: "blockchains",
    field: "id",
    uuid: true,
    name: (row) => networkTitle(row.name, row.network),
  },
];
async function nameSubjects(batch: AuditRow[]) {
  const known = new Map(names.value);
  for (const namer of NAMERS) {
    if (!can(viewer.value, namer.key)) continue;
    const ids = [
      ...new Set(
        batch.filter((row) => namer.types.includes(String(row.target_type))).map((row) => String(row.target_id)),
      ),
    ].filter((id) => (!namer.uuid || UUID.test(id)) && !namer.types.some((type) => known.has(`${type}:${id}`)));
    if (!ids.length) continue;
    try {
      const answer = await callAdminForthApi({
        path: "/get_resource_data",
        method: "POST",
        body: {
          source: "list",
          resourceId: namer.resourceId,
          filters: [{ field: namer.field, operator: "in", value: ids }],
          sort: [],
          limit: ids.length,
          offset: 0,
        },
      });
      for (const row of Array.isArray(answer?.data) ? answer.data : []) {
        const name = namer.name(row);
        if (name) for (const type of namer.types) known.set(`${type}:${String(row[namer.field])}`, name);
      }
    } catch {
      // Unnamed subjects keep their short ids.
    }
  }
  names.value = known;
}
async function loadRoles() {
  if (!can(viewer.value, "admin_roles:list")) return;
  try {
    const answer = await callAdminForthApi({
      path: "/get_resource_data",
      method: "POST",
      body: { source: "list", resourceId: "admin_roles", filters: [], sort: [], limit: 500, offset: 0 },
    });
    roleTitles.value = new Map(
      (Array.isArray(answer?.data) ? answer.data : []).map((role: { name: string; label?: unknown }) => [
        role.name,
        roleTitle(role, role.name),
      ]),
    );
  } catch {
    // Roles stay by their keys.
  }
}

// The Event dialog: the row at once, then its recorded payload where the viewer holds the field keys.
const sheet = ref<HTMLDialogElement | null>(null);
const shown = ref<EventRow | null>(null);
const detail = ref<AuditRow | null>(null);
const more = ref(false);
const mayPayload = computed(() => payloadAccess(viewer.value).changes);
const mayMeta = computed(() => payloadAccess(viewer.value).metadata);
const changes = computed(() =>
  mayPayload.value && detail.value ? changeRows(detail.value.before_state, detail.value.after_state) : [],
);
const quiet = computed(() => (!mayPayload.value ? "Withheld" : detail.value ? "Nothing changed" : ""));
const recordedMeta = computed(() =>
  mayMeta.value && detail.value?.metadata && typeof detail.value.metadata === "object"
    ? (detail.value.metadata as Record<string, unknown>)
    : null,
);
const metadata = computed(() =>
  Object.entries(recordedMeta.value ?? {})
    .filter(([key]) => key !== "actor_role")
    .map(([key, value]) => ({
      k: key[0].toUpperCase() + key.slice(1).replaceAll("_", " "),
      v: typeof value === "object" ? JSON.stringify(value) : String(value),
    })),
);

const RECORD_PAGES: Record<string, string> = {
  withdrawal: "withdrawals",
  blockchain: "blockchains",
  admin_role: "admin_roles",
  role: "admin_roles",
  deposit_gap_incident: "deposit_gaps",
  chain_transaction: "chain_transactions",
  chain_sync_checkpoint: "chain_sync_checkpoints",
  outbound_reconciliation_case: "outbound_reconciliation_cases",
};
function subjectLink(record: AuditRow): string {
  const type = String(record.target_type ?? ""),
    id = String(record.target_id ?? "");
  // A console payout request names its submission, before any payout exists.
  if (!id || record.action === "admin_console.withdrawals.create") return "";
  if (type === "admin_user" || type === "user")
    return can(viewer.value, "admin_users:list") ? `/resource/admin_users?user=${encodeURIComponent(id)}` : "";
  const resource = RECORD_PAGES[type];
  return resource && can(viewer.value, `${resource}:show`)
    ? `/resource/${resource}/show/${encodeURIComponent(id)}`
    : "";
}
const facts = computed(() => {
  const row = shown.value;
  if (!row) return [];
  const role = row.person
    ? recordedMeta.value?.actor_role
      ? (roleTitles.value.get(String(recordedMeta.value.actor_role)) ??
        roleTitle(undefined, String(recordedMeta.value.actor_role)))
      : mayMeta.value && detail.value
        ? "—"
        : "Withheld"
    : "Automation";
  return [
    { k: "Time", v: row.stamp || "—", to: "", quiet: false },
    {
      k: "Who",
      v: row.who,
      to:
        row.person && can(viewer.value, "admin_users:list")
          ? `/resource/admin_users?user=${encodeURIComponent(row.who)}`
          : "",
      quiet: false,
    },
    { k: "Role", v: role, to: "", quiet: role === "Withheld" },
    { k: "Subject", v: row.subject, to: subjectLink(row.record), quiet: false },
  ];
});

async function open(row: EventRow) {
  shown.value = row;
  detail.value = null;
  more.value = false;
  await nextTick();
  if (sheet.value && !sheet.value.open) sheet.value.showModal();
  // The record's payload: show access and the field keys decide what comes back.
  if (!can(viewer.value, "audit_events:show")) return;
  try {
    const answer = await callAdminForthApi({
      path: "/get_resource_data",
      method: "POST",
      body: {
        source: "show",
        resourceId: "audit_events",
        filters: [{ field: "id", operator: "eq", value: row.id }],
        sort: [],
        limit: 1,
        offset: 0,
      },
    });
    if (shown.value?.id === row.id && Array.isArray(answer?.data) && answer.data[0]) detail.value = answer.data[0];
  } catch {
    // The list's facts stay; Changes reads as withheld.
  }
}

// The filtered rows, newest first, up to the limit; events newer than the press stay out, so pages never shift.
async function exportCsv() {
  if (!total.value || exporting.value) return;
  exporting.value = true;
  const until = { field: "occurred_at", operator: "lte", value: new Date().toISOString() };
  try {
    const seen = new Map<string, AuditRow>();
    for (let offset = 0; offset < EXPORT_LIMIT; offset += 1000) {
      const answer = await query(offset, Math.min(1000, EXPORT_LIMIT - offset), [until]);
      if (!answer || answer.error || !Array.isArray(answer.data)) throw new Error("unreadable");
      for (const row of answer.data) seen.set(String(row.id), row);
      if (answer.data.length < 1000) break;
    }
    const link = document.createElement("a");
    link.href = URL.createObjectURL(new Blob([auditCsv([...seen.values()])], { type: "text/csv;charset=utf-8" }));
    link.download = `fiatless-audit-${today}.csv`;
    link.click();
    // Revoked on the next tick: revoking at once can cancel the download it just started.
    setTimeout(() => URL.revokeObjectURL(link.href), 0);
    exported.value = true;
    live.value =
      seen.size >= EXPORT_LIMIT
        ? `Exported the newest ${EXPORT_LIMIT.toLocaleString("en-GB")} events.`
        : `Exported ${seen.size} events.`;
  } catch {
    live.value = "Export failed. Try again.";
  } finally {
    exporting.value = false;
  }
}

onMounted(() => {
  void load();
  void loadRoles();
});
onBeforeUnmount(() => clearTimeout(typing));
</script>

<style scoped>
.audit-deny {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px 12px;
  min-height: 72px;
  box-sizing: border-box;
  padding: 12px 16px;
  border-radius: 10px;
  background: #151c23;
}
.audit-deny-title {
  margin: 0;
  font-size: 14px;
  line-height: 20px;
  font-weight: 600;
}
.audit-wait[class] {
  color: #9aa7b4;
  cursor: default;
}
.audit-wait:hover {
  background: #1c242d;
}

.audit-filters {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 12px;
  padding: 12px 16px;
}
.s-field.audit-search {
  flex: 1 1 180px;
  width: auto;
  max-width: 240px;
}
.audit-search::placeholder {
  color: #9aa7b4;
  opacity: 1;
}
.audit-pick {
  box-sizing: border-box;
  min-width: 0;
  min-height: 44px;
  padding: 0 8px 0 12px;
  border: 1px solid #2c3742;
  border-radius: 8px;
  background: #1c242d;
  color: #e9eef4;
  font: inherit;
  font-size: 14px;
  color-scheme: dark;
  cursor: pointer;
}
.audit-days {
  display: inline-flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}
.s-field.audit-day {
  width: auto;
  color-scheme: dark;
}
.audit-text {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-width: 44px;
  min-height: 44px;
  padding: 0;
  border: 0;
  background: transparent;
  color: #6ba6ff;
  font: inherit;
  font-weight: 600;
  cursor: pointer;
}
.audit-text:hover {
  text-decoration: underline;
}

.audit-scroll {
  overflow-x: auto;
}
.audit-table {
  min-width: 760px;
}
.audit-grid {
  display: grid;
  grid-template-columns: minmax(0, 0.8fr) minmax(0, 1.2fr) minmax(0, 1.4fr) minmax(0, 1.4fr) 16px;
  align-items: center;
  gap: 16px;
}
.audit-head {
  min-height: 44px;
  padding: 0 16px;
  color: #9aa7b4;
}
.audit-row {
  position: relative;
  min-height: 52px;
  padding: 0 16px;
  box-sizing: border-box;
  border-top: 1px solid #212b35;
}
.audit-row:hover {
  background: #1c242d;
}
.audit-when {
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
}
.audit-clip {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.audit-act {
  display: flex;
  min-width: 0;
}
/* The action is the row's button; its click area is the whole row. */
.audit-go {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  min-width: 44px;
  max-width: 100%;
  min-height: 44px;
  padding: 0;
  border: 0;
  background: transparent;
  color: #e9eef4;
  font: inherit;
  font-weight: 500;
  text-align: left;
  cursor: pointer;
}
.audit-go.s-warn {
  color: #f2b45c;
}
.audit-go.s-bad {
  color: #ff8a80;
}
.audit-go.s-good {
  color: #5dd6a0;
}
.audit-go::after {
  content: "";
  position: absolute;
  inset: 0;
}
.audit-chev {
  justify-self: end;
}
.audit-none {
  margin: 0;
  padding: 24px 16px;
  border-top: 1px solid #212b35;
  text-align: center;
}
.audit-empty {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px 16px;
  min-height: 72px;
  box-sizing: border-box;
  padding: 12px 16px;
  border-top: 1px solid #212b35;
  font-weight: 600;
}
.audit-foot {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding: 8px 16px;
  border-top: 1px solid #212b35;
}
.s-btn.audit-page {
  width: 44px;
  padding: 0;
}
.s-btn.audit-page:disabled {
  color: #6b7785;
  opacity: 1;
}

/* The Event dialog: a sheet on the right, below the plate. */
.audit-sheet {
  position: fixed;
  inset: var(--console-plate, 0px) 0 0 auto;
  width: min(520px, 100vw);
  max-width: 100vw;
  height: auto;
  max-height: none;
  margin: 0;
  padding: 0;
  box-sizing: border-box;
  overflow-y: auto;
  border: 0;
  border-left: 1px solid #212b35;
  background: #151c23;
  color: #e9eef4;
  font-size: 14px;
  line-height: 20px;
  overscroll-behavior: contain;
}
.audit-sheet::backdrop {
  inset: var(--console-plate, 0px) 0 0 0;
  background: rgb(11 16 21 / 72%);
  overflow: hidden;
  overscroll-behavior: contain;
}
.sheet-head {
  display: flex;
  align-items: center;
  gap: 8px;
  height: 56px;
  box-sizing: border-box;
  padding: 0 8px 0 24px;
  border-bottom: 1px solid #212b35;
}
.sheet-title {
  flex: 1 1 auto;
  min-width: 0;
  margin: 0;
  font-size: 14px;
  line-height: 20px;
  font-weight: 600;
}
.sheet-x:hover {
  color: #e9eef4;
}
.sheet-big {
  display: flex;
  align-items: center;
  gap: 8px;
  margin: 0;
  padding: 24px;
  font-size: 20px;
  line-height: 28px;
  font-weight: 600;
  overflow-wrap: anywhere;
}
.sheet-facts {
  margin: 0;
  padding: 0 24px;
}
.sheet-facts > div {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 16px;
  min-height: 44px;
  border-top: 1px solid #212b35;
}
.sheet-facts dd {
  margin: 0;
  min-width: 0;
  display: flex;
  justify-content: flex-end;
  text-align: right;
  overflow-wrap: anywhere;
}
.sheet-value {
  font-variant-numeric: tabular-nums;
}
.sheet-changes {
  margin-top: 8px;
  padding: 16px 24px 8px;
  border-top: 1px solid #212b35;
}
.sheet-h3 {
  margin: 0 0 4px;
  font-size: 14px;
  line-height: 20px;
  font-weight: 600;
}
.sheet-chg {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  align-items: center;
  gap: 16px;
}
.sheet-chg-head {
  min-height: 36px;
  color: #9aa7b4;
}
.sheet-chg-row {
  min-height: 44px;
  padding: 4px 0;
  box-sizing: border-box;
  border-top: 1px solid #212b35;
  overflow-wrap: anywhere;
  font-variant-numeric: tabular-nums;
}
.sheet-quiet {
  display: flex;
  align-items: center;
  min-height: 44px;
  margin: 0;
}
.sheet-more {
  border-top: 1px solid #212b35;
}
.s-row.sheet-more-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding: 0 24px;
  font-weight: 600;
}
.sheet-details {
  padding-bottom: 16px;
}

@media (max-width: 819px) {
  .s-field.audit-search {
    flex: 1 1 100%;
    max-width: none;
  }
  .audit-pick {
    flex: 1 1 120px;
  }
  .audit-table {
    min-width: 0;
  }
  .audit-head,
  .audit-chev {
    display: none;
  }
  /* A long email truncates rather than crushing the action. */
  .audit-row.audit-grid {
    grid-template-columns: minmax(0, 1fr) fit-content(45%);
    gap: 0 12px;
    padding: 4px 16px 10px;
  }
  .audit-act {
    grid-area: 1 / 1;
  }
  .audit-subject {
    grid-area: 2 / 1;
  }
  .audit-when {
    grid-area: 1 / 2;
    justify-self: end;
  }
  /* Not stretched, so its width is its nowrap text's unless the column bounds it. */
  .audit-who {
    grid-area: 2 / 2;
    justify-self: end;
    max-inline-size: 100%;
  }
  .sheet-head {
    padding-left: 16px;
  }
  .sheet-big,
  .sheet-facts,
  .sheet-changes,
  .s-row.sheet-more-row {
    padding-left: 16px;
    padding-right: 16px;
  }
}
</style>
