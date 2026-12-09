<template>
  <!-- The injected area defaults to a dim text colour in dark mode, so the root names its own. -->
  <div class="role-permissions-editor w-full min-w-0 space-y-5 text-consoleText" :data-editable="editable">
    <div class="permission-summary">
      <div>
        <h2 class="permission-eyebrow">Granted</h2>
        <p class="permission-total">
          {{ selectedCount }} <span>of {{ allKeys.length }}</span>
        </p>
        <p class="text-consoleTextDim">{{ selectedHighRiskCount }} high risk</p>
      </div>
      <p v-if="editable" role="status" aria-live="polite" class="text-sm text-consoleWarning">
        {{ changedCount ? `${changedCount} changed, not saved` : "" }}
      </p>
    </div>
    <p class="flex items-center gap-1.5 text-consoleTextDim">
      <span class="h-2.5 w-2.5 shrink-0 rounded border border-pillWarningEdge bg-pillWarningFill" aria-hidden="true" />
      Boxed: high risk, writes or reveals data
    </p>

    <p
      v-if="wildcard"
      :role="editable ? 'alert' : 'note'"
      class="rounded border border-pillWarningEdge bg-pillWarningFill p-2 text-sm text-consoleWarning"
    >
      {{
        editable
          ? "Full access. Saving replaces it with the ticked list, which leaves out future permissions."
          : "Full access, including future permissions."
      }}
    </p>

    <p v-if="strays.length > 0 && allKeys.length > 0" class="text-sm text-consoleTextDim">
      {{ strays.length }} stored key{{ strays.length === 1 ? "" : "s" }} grant nothing:
      <code class="break-all">{{ strays.join(", ") }}</code>.<template v-if="editable">
        Saving drops {{ strays.length === 1 ? "it" : "them" }}.</template
      >
    </p>

    <div v-if="offerBasedOn && (roles.length > 0 || basedOnError)" class="space-y-1">
      <!-- Not a <label>: afcl Select renders its own per-option labels, and its input has a shared hardcoded id. -->
      <template v-if="roles.length > 0">
        <p class="block text-sm font-medium text-consoleText">Based on</p>
        <Select
          class="mt-1 w-full sm:w-96"
          v-model="basedOn"
          :options="roles"
          placeholder="Start from an existing role"
          @update:modelValue="copyFrom"
        />
      </template>
      <p v-if="basedOnError" role="alert" class="text-sm text-consoleNegative">
        {{ basedOnError }}
      </p>
      <p v-else class="text-consoleTextDim">Copies that role's ticks; no link is kept.</p>
    </div>

    <p v-if="grid.length === 0" class="text-sm text-consoleTextDim" role="status">
      The permission catalog is unavailable. Reload the page.
    </p>

    <section v-for="section in grid" :key="section.title" class="permission-section">
      <div class="permission-section-heading">
        <label v-if="editable" class="permission-check">
          <input
            type="checkbox"
            :checked="section.keys.length > 0 && countOf(section.keys) === section.keys.length"
            :indeterminate="countOf(section.keys) > 0 && countOf(section.keys) < section.keys.length"
            @change="apply(section.keys, ($event.target as HTMLInputElement).checked)"
          />
          <span class="permission-box" aria-hidden="true"></span>
          <span class="sr-only">All {{ section.title }} permissions</span>
        </label>
        <h3 class="text-sm font-semibold text-consoleText">{{ section.title }}</h3>
        <span class="tabular-nums text-consoleTextDim">{{ countOf(section.keys) }} of {{ section.keys.length }}</span>
      </div>

      <!-- Scrolls sideways only when it must. -->
      <div
        class="permission-scroll"
        :class="{ 'overflow-x-auto': section.columns.length > 1 }"
        :tabindex="scrollable(section) ? 0 : undefined"
        :role="scrollable(section) ? 'region' : undefined"
        :aria-label="
          scrollable(section) ? `${section.title} permissions; scroll horizontally on small screens` : undefined
        "
      >
        <table
          class="permission-table text-left text-sm text-consoleText"
          :class="section.columns.length === 1 ? 'permission-table-single' : 'min-w-[34rem]'"
        >
          <caption v-if="!editable" class="sr-only">
            {{
              section.title
            }}:
            {{
              countOf(section.keys)
            }}
            of
            {{
              section.keys.length
            }}
            permissions granted
          </caption>
          <thead class="bg-consoleSurface text-consoleTextDim">
            <tr>
              <th scope="col" class="py-2 pr-4 font-medium"><span class="sr-only">Permission</span></th>
              <th
                v-for="column in section.columns"
                :key="column.id"
                scope="col"
                class="px-2 py-2 text-center font-medium"
              >
                <label v-if="editable && column.keys.length" class="permission-check permission-column-toggle">
                  <input
                    type="checkbox"
                    :checked="countOf(column.keys) === column.keys.length"
                    :indeterminate="countOf(column.keys) > 0 && countOf(column.keys) < column.keys.length"
                    @change="apply(column.keys, ($event.target as HTMLInputElement).checked)"
                  />
                  <span class="permission-box" aria-hidden="true"></span>
                  <span>{{ column.label }}</span>
                  <span class="sr-only"> — all {{ section.title }} subjects</span>
                </label>
                <span v-else>{{ column.label }}</span>
              </th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="row in section.rows" :key="row.id" class="border-t border-consoleLine">
              <th scope="row" class="py-2 pr-4 align-top text-left font-normal">
                <div class="flex items-center gap-2 font-medium text-consoleText">
                  <label v-if="editable" class="permission-check">
                    <input
                      type="checkbox"
                      :checked="row.keys.length > 0 && countOf(row.keys) === row.keys.length"
                      :indeterminate="countOf(row.keys) > 0 && countOf(row.keys) < row.keys.length"
                      @change="apply(row.keys, ($event.target as HTMLInputElement).checked)"
                    />
                    <span class="permission-box" aria-hidden="true"></span>
                    <span class="sr-only">All {{ row.label }} permissions</span>
                  </label>
                  {{ row.label }}
                </div>
              </th>
              <td
                v-for="(cell, cellIndex) in row.cells"
                :key="cellIndex"
                class="px-2 py-1 align-top text-center"
                :title="cell.title"
              >
                <template v-if="cell.missing">
                  <span class="text-consoleTextDim" aria-hidden="true">—</span>
                  <span class="sr-only">{{ cell.title }}</span>
                </template>
                <!-- Native label + checkbox so the whole cell is clickable; afcl's Checkbox brings a label that cannot nest. -->
                <label
                  v-else-if="editable"
                  class="permission-check mx-auto rounded-lg"
                  :class="cell.high ? HIGH_CHIP : ''"
                >
                  <input type="checkbox" :checked="selected.has(cell.key)" @change="toggle(cell.key, $event)" />
                  <span class="permission-box" aria-hidden="true"></span>
                  <span class="sr-only"
                    >{{ cell.label
                    }}{{ originalSelected.has(cell.key) !== selected.has(cell.key) ? ", changed" : "" }}</span
                  >
                  <span
                    v-if="originalSelected.has(cell.key) !== selected.has(cell.key)"
                    class="permission-change"
                    aria-hidden="true"
                  ></span>
                </label>
                <template v-else>
                  <span
                    class="mx-auto flex h-7 w-7 items-center justify-center rounded"
                    :class="cell.high && selected.has(cell.key) ? HIGH_CHIP : ''"
                  >
                    <svg
                      v-if="selected.has(cell.key)"
                      class="h-4 w-4"
                      :class="
                        cell.high
                          ? 'text-consoleWarning text-consoleWarning'
                          : 'text-consolePositive text-consolePositive'
                      "
                      viewBox="0 0 24 24"
                      fill="none"
                      stroke="currentColor"
                      stroke-width="2.5"
                      aria-hidden="true"
                    >
                      <path stroke-linecap="round" stroke-linejoin="round" d="M5 13l4 4L19 7" />
                    </svg>
                    <span v-else class="text-consoleTextDim" aria-hidden="true">–</span>
                  </span>
                  <span class="sr-only">
                    {{ cell.label }}:
                    {{
                      selected.has(cell.key)
                        ? cell.high
                          ? "granted; writes or reveals data"
                          : "granted"
                        : "not granted"
                    }}
                  </span>
                </template>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </section>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { Select } from "@/afcl";
import { callAdminForthApi } from "@/utils";
import { adoptionOf, emissionFor, keysFrom, selectionFrom } from "../lib/rolePermissions";

// The grid's shape arrives in meta.catalog, never fetched; a null cell means no such key, not "not granted".
// One component serves show, create and edit: meta.readonly says which.

type PermissionRisk = "normal" | "high";

interface CatalogSubject {
  id: string;
  label: string;
  description?: string;
  cells: Record<string, { key: string; risk: PermissionRisk } | null>;
}

interface CatalogSection {
  title: string;
  actions: { id: string; label: string }[];
  subjects: CatalogSubject[];
}

// On the show page AdminForth passes record and meta but no value, hence valueOf().
const props = defineProps<{
  column?: unknown;
  value?: unknown;
  record?: unknown;
  meta?: unknown;
  resource?: unknown;
  adminUser?: unknown;
  readonly?: boolean;
}>();
const emit = defineEmits<{ (e: "update:value", value: string[]): void }>();

/** High risk, said with a shape as well as a hue. */
const HIGH_CHIP = "border border-pillWarningEdge bg-pillWarningFill";

const meta = computed(() => (props.meta ?? {}) as { catalog?: CatalogSection[]; readonly?: boolean });
const sections = computed<CatalogSection[]>(() => (Array.isArray(meta.value.catalog) ? meta.value.catalog : []));
const editable = computed(() => meta.value.readonly !== true && props.readonly !== true);

function valueOf(): unknown {
  if (props.value !== undefined && props.value !== null) return props.value;
  const name = (props.column as { name?: unknown } | undefined)?.name;
  const column = typeof name === "string" && name.length > 0 ? name : "permissions";
  return (props.record as Record<string, unknown> | undefined)?.[column];
}
const rawValue = computed(() => valueOf());

const grid = computed(() =>
  sections.value.map((section) => {
    const actions = Array.isArray(section.actions) ? section.actions : [];
    const subjects = Array.isArray(section.subjects) ? section.subjects : [];
    const rows = subjects.map((subject) => {
      const cells = actions.map((action) => {
        const cell = subject.cells?.[action.id] ?? null;
        const label = `${subject.label} — ${action.label}`;
        if (!cell) {
          return {
            missing: true,
            key: "",
            high: false,
            label,
            title: `${action.label} does not exist for ${subject.label}.`,
          };
        }
        return {
          missing: false,
          key: cell.key,
          high: cell.risk === "high",
          label,
          title: cell.risk === "high" ? `${cell.key} — high risk: this writes or reveals data.` : cell.key,
        };
      });
      return {
        id: subject.id,
        label: subject.label,
        cells,
        keys: cells.filter((cell) => !cell.missing).map((cell) => cell.key),
      };
    });
    return {
      title: section.title,
      rows,
      columns: actions.map((action, actionIndex) => ({
        id: action.id,
        label: action.label,
        keys: rows
          .map((row) => row.cells[actionIndex])
          .filter((cell) => cell && !cell.missing)
          .map((cell) => cell.key),
      })),
      keys: rows.flatMap((row) => row.keys),
    };
  }),
);
const scrollable = (section: { columns: unknown[] }) => !editable.value && section.columns.length > 1;
const allKeys = computed(() => [...new Set(grid.value.flatMap((section) => section.keys))]);

const selected = ref(new Set<string>());
const originalSelected = ref(new Set<string>());
const wildcard = ref(false);
const strays = ref<string[]>([]);
const selectedCount = computed(() => selected.value.size);
const selectedHighRiskCount = computed(
  () =>
    new Set(
      grid.value.flatMap((section) =>
        section.rows.flatMap((row) =>
          row.cells.filter((cell) => cell.high && selected.value.has(cell.key)).map((cell) => cell.key),
        ),
      ),
    ).size,
);
const changedCount = computed(
  () => allKeys.value.filter((key) => originalSelected.value.has(key) !== selected.value.has(key)).length,
);
const countOf = (keys: readonly string[]) => keys.filter((key) => selected.value.has(key)).length;

// Our last emission, so its echo back through `record` is not taken as an outside change.
// Null, not "", so an empty incoming list still counts as the first sync.
let echo: string | null = null;

function emitNow() {
  const emission = emissionFor(selected.value, echo);
  if (!emission) return;
  echo = emission.echo;
  emit("update:value", emission.keys);
}

/** True when an OUTSIDE value was adopted; false when it was our own echo. */
function syncFrom(value: unknown): boolean {
  const adoption = adoptionOf(value, echo, allKeys.value);
  if (!adoption) return false;
  wildcard.value = adoption.wildcard;
  strays.value = adoption.strays;
  selected.value = adoption.selected;
  originalSelected.value = new Set(adoption.selected);
  return true;
}

const needsRewrite = () =>
  // Never against an empty catalog: every key would read as a stray and the save would wipe the role's grants.
  allKeys.value.length > 0 && (wildcard.value || strays.value.length > 0);

function toggle(key: string, event: Event) {
  apply([key], (event.target as HTMLInputElement).checked);
}

function apply(keys: readonly string[], on: boolean) {
  for (const key of keys) {
    if (!key) continue;
    if (on) selected.value.add(key);
    else selected.value.delete(key);
  }
  emitNow();
}

// Watched, not read once: the record may load late, and an early snapshot would save an empty list.
syncFrom(rawValue.value);
watch(rawValue, (value) => {
  // Only an outside change may trigger the rewrite; wildcard and strays stay set, so re-emitting on them loops forever.
  if (syncFrom(value) && needsRewrite() && editable.value) emitNow();
});

// Read once: on create the name is typed by hand, so a reactive check would hide this mid-form.
const creating = !(props.record as { name?: unknown } | undefined)?.name;
const offerBasedOn = computed(() => editable.value && creating);
const roles = ref<{ label: string; value: string }[]>([]);
const rolePermissions = new Map<string, string[]>();
const basedOn = ref<string | null>(null);
const basedOnError = ref("");

async function loadRoles() {
  try {
    // AdminForth's list endpoint, so the resource's gates apply; it returns list-hidden columns and strips only backendOnly ones.
    const answer = await callAdminForthApi({
      path: "/get_resource_data",
      method: "POST",
      body: {
        source: "list",
        resourceId: "admin_roles",
        limit: 100,
        offset: 0,
        filters: [],
        sort: [{ field: "name", direction: "asc" }],
      },
    });
    if (!answer || answer.error) {
      basedOnError.value = "Roles unavailable to copy from.";
      return;
    }
    const rows: Record<string, unknown>[] = Array.isArray(answer.data) ? answer.data : [];
    for (const row of rows) {
      const name = typeof row.name === "string" ? row.name : "";
      if (!name) continue;
      rolePermissions.set(name, keysFrom(row.permissions));
      const label = typeof row.label === "string" && row.label ? row.label : name;
      roles.value.push({ value: name, label });
    }
  } catch (cause: unknown) {
    console.error(`role list failed: ${cause instanceof Error ? cause.message : String(cause)}`);
    basedOnError.value = "Roles unavailable to copy from.";
  }
}

function copyFrom(name: unknown) {
  // The Select clears its own value while searching; that is not a choice.
  const keys = rolePermissions.get(typeof name === "string" ? name : "");
  if (!keys) return;
  selected.value = selectionFrom(keys, allKeys.value);
  wildcard.value = false;
  strays.value = [];
  emitNow();
}

onMounted(() => {
  // Emit the explicit list now: the backend refuses `*` and stray keys on save.
  if (needsRewrite() && editable.value) emitNow();
  if (offerBasedOn.value) void loadRoles();
});
</script>

<style scoped>
/* Only the group hosting this editor drops the vendor label/value columns. */
:global(.af-resource-parent div:has(> table > tbody > tr > td .role-permissions-editor)) {
  border: 0;
  border-radius: 0;
  overflow: visible;
}
:global(.af-resource-parent table:has(.role-permissions-editor)),
:global(.af-resource-parent table:has(.role-permissions-editor) > tbody),
:global(.af-resource-parent table:has(.role-permissions-editor) > tbody > tr) {
  display: block;
  width: 100%;
}
:global(.af-resource-parent table:has(.role-permissions-editor) > thead),
:global(.af-resource-parent table:has(.role-permissions-editor) > tbody > tr > td:first-child) {
  display: none;
}
:global(.af-resource-parent table:has(.role-permissions-editor) > tbody > tr > td:last-child) {
  display: block;
  width: 100%;
  padding: 0 !important;
  white-space: normal;
}
:global(.af-resource-parent:has(.role-permissions-editor) form > .flex > div:first-child) {
  max-width: 800px;
}
/* Moves the vendor action bar (keeping its save handler and leave guard) on editable views only. */
:global(.af-resource-parent > .relative:has(.role-permissions-editor[data-editable="true"])) {
  display: flex;
  flex-direction: column;
}
:global(.af-resource-parent > .relative:has(.role-permissions-editor[data-editable="true"]) > div:first-child) {
  order: 2;
  position: sticky;
  bottom: 0;
  z-index: 20;
  margin-top: 20px;
  padding: 12px 0;
  border-top: 1px solid #2c3742;
  background: #0e1318;
}
:global(
  .af-resource-parent
    > .relative:has(.role-permissions-editor[data-editable="true"])
    > div:first-child
    > div:first-child
) {
  justify-content: flex-end;
  margin-bottom: 0;
}
:global(.af-resource-parent > .relative:has(.role-permissions-editor[data-editable="true"]) > div:first-child nav) {
  margin-right: auto;
}
:global(
  .af-resource-parent
    > .relative:has(.role-permissions-editor[data-editable="true"])
    > div:first-child
    > div:first-child
    > div
    > button:nth-of-type(2)
) {
  color: #0b1015;
  background: #6ba6ff;
  border-color: #6ba6ff;
}
:global(
  .af-resource-parent
    > .relative:has(.role-permissions-editor[data-editable="true"])
    > div:first-child
    > div:first-child
    > div
    > button:nth-of-type(2):hover:not(:disabled)
) {
  background: #7fb3ff;
  border-color: #7fb3ff;
}
.permission-summary {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding: 16px;
  border-radius: 10px;
  background: #151c23;
}
.permission-eyebrow {
  margin: 0;
  font-size: 14px;
  line-height: 20px;
  font-weight: 400;
  color: #9aa7b4;
}
.permission-total {
  margin: 4px 0 0;
  font-size: 20px;
  line-height: 28px;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
}
.permission-total span {
  font-size: 14px;
  color: #9aa7b4;
  font-weight: 400;
}
.permission-section {
  border-radius: 10px;
  background: #151c23;
}
.permission-section-heading {
  min-height: 44px;
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  padding: 4px 12px;
  background: #1c242d;
  border-bottom: 1px solid #212b35;
  border-radius: 10px 10px 0 0;
}
.permission-table {
  width: 100%;
  table-layout: fixed;
}
/* Keep absolute screen-reader labels inside the horizontal scroll region. */
.permission-scroll {
  position: relative;
}
.permission-table th:first-child {
  width: 36%;
  padding-left: 12px;
}
.permission-table tbody td {
  padding-top: 6px;
  padding-bottom: 16px;
  vertical-align: middle;
}
:global(html.dark .af-resource-parent .role-permissions-editor .permission-table th) {
  padding: 7px 8px;
}
:global(html.dark .af-resource-parent .role-permissions-editor .permission-table th:first-child) {
  padding-left: 12px;
}
:global(html.dark .af-resource-parent .role-permissions-editor .permission-table td) {
  padding: 6px 8px 16px;
}
/* A 44px checkbox: the native input covers its label unseen; the 16px box after it is what shows. */
.permission-check {
  position: relative;
  display: inline-flex;
  flex-shrink: 0;
  align-items: center;
  justify-content: center;
  min-width: 44px;
  min-height: 44px;
  cursor: pointer;
}
/* Centred at 44px or more, whatever border the label carries. */
.permission-check > input {
  position: absolute;
  left: 50%;
  top: 50%;
  width: max(100%, 44px);
  height: max(100%, 44px);
  margin: 0;
  transform: translate(-50%, -50%);
  opacity: 0;
  cursor: pointer;
}
.permission-box {
  width: 16px;
  height: 16px;
  box-sizing: border-box;
  border: 2px solid #6b7785;
  border-radius: 4px;
}
.permission-check > input:checked + .permission-box {
  border-color: #6ba6ff;
  background: #6ba6ff
    url("data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 24 24' fill='none' stroke='%230B1015' stroke-width='3.5' stroke-linecap='round' stroke-linejoin='round'%3E%3Cpath d='M5 12.5l4.5 4.5L19 7.5'/%3E%3C/svg%3E")
    center/12px no-repeat;
}
.permission-check > input:indeterminate + .permission-box {
  border-color: #6ba6ff;
  background: #6ba6ff linear-gradient(#0b1015, #0b1015) center/8px 2px no-repeat;
}
.permission-check > input:focus-visible + .permission-box {
  outline: 2px solid #7fb3ff;
  outline-offset: 2px;
}
.permission-column-toggle {
  gap: 6px;
}
/* Changed and not saved: the S amber dot. */
.permission-change {
  position: absolute;
  top: 6px;
  right: 0;
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: #f2b45c;
}
.role-permissions-editor[data-editable="false"] .permission-summary {
  align-items: flex-start;
}
.role-permissions-editor[data-editable="false"] .permission-total {
  margin: 6px 0;
}
.permission-table-single th:first-child {
  width: auto;
}
.permission-table-single th:last-child {
  width: 7rem;
}
.role-permissions-editor[data-editable="false"] .permission-section-heading {
  min-height: 48px;
  padding: 8px 12px;
}
.role-permissions-editor[data-editable="false"] .permission-scroll:focus-visible {
  outline: 2px solid #7fb3ff;
  outline-offset: -2px;
}
:global(html.dark .af-resource-parent .role-permissions-editor[data-editable="false"] .permission-table tbody th),
:global(html.dark .af-resource-parent .role-permissions-editor[data-editable="false"] .permission-table tbody td) {
  padding-top: 10px;
  padding-bottom: 10px;
  vertical-align: middle;
}
@media (max-width: 600px) {
  .permission-summary {
    align-items: flex-start;
    flex-direction: column;
  }
}
</style>
