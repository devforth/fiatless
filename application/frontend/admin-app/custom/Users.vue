<template>
  <section class="users-page text-consoleText" :aria-busy="loading">
    <header class="page-heading">
      <div>
        <h1>Users</h1>
        <p>{{ users.length }} accounts that can sign in to this console.<template v-if="rolesReady"> {{ administratorCount }} can administer roles.</template></p>
      </div>
      <div class="heading-actions">
        <label v-if="can(session, 'admin_users:filter')" class="search"><span class="sr-only">Search users by email</span><input v-model="search" type="search" placeholder="Search users by email" /></label>
        <a v-if="can(session, 'admin_users:create')" class="primary-button" :href="`${CONSOLE_BASE_URL}/resource/admin_users/create`">+ New user</a>
      </div>
    </header>

    <div class="guidance">
      <strong>Deleting or demoting the last role administrator is refused.</strong>
      <p v-if="rolesReady">{{ administratorCount === 1 ? 'One account can still edit roles. Its Delete action is unavailable until another account holds that access.' : `${administratorCount} accounts can edit roles today. Each deletion is checked again before it is saved, and Audit Events keeps the record.` }}</p>
      <p v-else>Role grants are unavailable. The server checks who can still administer roles before saving any change.</p>
    </div>
    <p v-if="error" role="alert" class="message text-consoleNegative">{{ error }}</p>
    <p v-if="roleError" class="message text-consoleWarning">{{ roleError }}</p>
    <p v-if="notice" role="status" class="message">{{ notice }}</p>

    <div class="table-wrap">
      <table>
        <caption class="sr-only">Console accounts, their roles and effective grants</caption>
        <thead><tr>
          <th v-for="column in columns" :key="column.key" :class="{ numeric: ['grants', 'created_at'].includes(column.key) }" :aria-sort="sortKey === column.key ? (descending ? 'descending' : 'ascending') : 'none'">
            <button type="button" @click="sort(column.key)">{{ column.label }} <span aria-hidden="true">{{ sortKey === column.key ? (descending ? '↓' : '↑') : '↕' }}</span></button>
          </th>
          <th class="numeric">Row</th>
        </tr></thead>
        <tbody>
          <tr v-for="user in pageRows" :key="user.id">
            <td><a v-if="can(session, 'admin_users:show')" :href="userHref(user, 'show')">{{ user.email }}</a><span v-else>{{ user.email }}</span><span v-if="String(session?.dbUser?.id) === user.id" class="you-badge">you</span></td>
            <td><span>{{ roleOf(user)?.label || roleName(user) }}</span><small class="mono">{{ roleName(user) }}</small></td>
            <td class="numeric">
              <template v-if="grantCount(user) !== null"><span class="mono">{{ grantCount(user) }} <span class="muted">of {{ catalogKeys.length }}</span></span><div class="grant-track" aria-hidden="true"><span :style="{ width: `${catalogKeys.length ? Number(grantCount(user)) / catalogKeys.length * 100 : 0}%` }"></span></div></template>
              <span v-else class="muted">Unavailable</span>
            </td>
            <td class="numeric mono">{{ formatConsoleDateTime(user.created_at) || '—' }}</td>
            <td class="row-actions">
              <details v-if="can(session, 'admin_users:show') || can(session, 'admin_users:delete')" @toggle="closeOtherMenus($event)" @keydown.esc="($event.currentTarget as HTMLDetailsElement).open = false">
                <summary :aria-label="`Actions for ${user.email}`">•••</summary>
                <div class="action-menu">
                  <a v-if="can(session, 'admin_users:show')" :href="userHref(user, 'show')">Open</a>
                  <a v-if="can(session, 'admin_users:show') && can(session, 'admin_users:edit') && !outranks(user)" :href="userHref(user, 'edit')">Edit role or password</a>
                  <template v-if="can(session, 'admin_users:delete')">
                    <p v-if="deleteReason(user)" class="muted">{{ deleteReason(user) }}</p>
                    <button v-else type="button" class="text-consoleNegative" @click="requestDelete(user, $event)">Delete user…</button>
                  </template>
                </div>
              </details>
              <span v-if="isLastAdministrator(user)" class="last-admin">Last administrator</span>
            </td>
          </tr>
          <tr v-if="!pageRows.length"><td colspan="5" class="empty">{{ loading ? 'Loading users…' : 'No users match this search.' }}</td></tr>
        </tbody>
      </table>
    </div>
    <footer class="table-footer">
      <span>Showing {{ filtered.length ? (page - 1) * pageSize + 1 : 0 }}–{{ Math.min(page * pageSize, filtered.length) }} of {{ filtered.length }} accounts · sorted by {{ columns.find(column => column.key === sortKey)?.label.toLowerCase() }}, {{ descending ? 'descending' : 'ascending' }}</span>
      <div><button type="button" :disabled="page === 1" @click="page--" aria-label="Previous page">‹</button><span>Page {{ page }} of {{ pages }}</span><button type="button" :disabled="page >= pages" @click="page++" aria-label="Next page">›</button><label>Rows <select v-model.number="pageSize"><option>25</option><option>50</option><option>100</option></select></label></div>
    </footer>

    <Dialog ref="deleteDialog" header="Delete user" :buttons="deleteButtons" :beforeCloseFunction="async () => !deleting">
      <div v-if="deletingUser" class="delete-body">
        <p>Remove <strong>{{ deletingUser.email }}</strong> from this console? This cannot be undone. Audit Events keeps the record.</p>
        <label for="confirm-user-email">Type the account's email to confirm</label>
        <input id="confirm-user-email" v-model="confirmation" type="email" autocomplete="off" :placeholder="deletingUser.email" :disabled="deleting" @keydown.enter="removeUser" />
        <p v-if="deleteError" role="alert" class="text-consoleNegative">{{ deleteError }}</p>
      </div>
    </Dialog>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue';
import { useRoute } from 'vue-router';
import { useCoreStore } from '@/stores/core';
import { callAdminForthApi } from '@/utils';
import { Dialog } from '@/afcl';
import { can, permissionsOf } from './can';
import { keysFrom, selectionFrom } from './rolePermissions';
import { chainRecordId } from './chainStatus';
import { formatConsoleDateTime } from './consoleDate';
import { CONSOLE_BASE_URL } from './consoleUrl';

type User = { id: string; email: string; role: unknown; created_at: unknown };
type Role = { name: string; label: string; permissions: unknown };
const core = useCoreStore();
const route = useRoute();
const session = computed(() => core.adminUser);
const users = ref<User[]>([]);
const roles = ref<Role[]>([]);
const loading = ref(false);
const rolesReady = ref(false);
const error = ref('');
const roleError = ref('');
const notice = ref('');
const search = ref('');
const page = ref(1);
const pageSize = ref(25);
const sortKey = ref('email');
const descending = ref(false);
const columns = [{ key: 'email', label: 'Email' }, { key: 'role', label: 'Role' }, { key: 'grants', label: 'Grants' }, { key: 'created_at', label: 'Created' }];
const catalogKeys = computed<string[]>(() => [...new Set(((route.meta.catalog ?? []) as { subjects: { cells: Record<string, { key: string } | null> }[] }[]).flatMap(section => section.subjects.flatMap(subject => Object.values(subject.cells).flatMap(cell => cell ? [cell.key] : []))))]);
const roleName = (user: User) => chainRecordId(user.role);
const roleOf = (user: User) => roles.value.find(role => role.name === roleName(user));
const grantCount = (user: User): number | null => roleOf(user) && catalogKeys.value.length ? selectionFrom(keysFrom(roleOf(user)?.permissions), catalogKeys.value).size : null;
const administers = (user: User) => ['admin_roles:edit', 'admin_roles:show'].every(key => can({ permissions: keysFrom(roleOf(user)?.permissions) }, key));
const administratorCount = computed(() => users.value.filter(administers).length);
const isLastAdministrator = (user: User) => rolesReady.value && administratorCount.value === 1 && administers(user);
const outranks = (user: User) => {
  const actor = permissionsOf(session.value);
  return !actor.has('*') && keysFrom(roleOf(user)?.permissions).some(key => !actor.has(key));
};
const deleteReason = (user: User) => isLastAdministrator(user) ? 'Last administrator — grant role administration to another account first.' : outranks(user) ? 'This account holds permissions your role cannot change.' : '';
const userHref = (user: User, action: string) => `${CONSOLE_BASE_URL}/resource/admin_users/${action}/${encodeURIComponent(user.id)}`;
const filtered = computed(() => users.value.filter(user => user.email.toLowerCase().includes(search.value.trim().toLowerCase())).slice().sort((a, b) => {
  const value = (user: User) => sortKey.value === 'role' ? (roleOf(user)?.label || roleName(user)) : sortKey.value === 'grants' ? (grantCount(user) ?? -1) : String(user[sortKey.value as 'email' | 'created_at'] ?? '');
  const left = value(a), right = value(b);
  const comparison = typeof left === 'number' && typeof right === 'number' ? left - right : String(left).localeCompare(String(right));
  return (comparison || a.email.localeCompare(b.email)) * (descending.value ? -1 : 1);
}));
const pages = computed(() => Math.max(1, Math.ceil(filtered.value.length / pageSize.value)));
const pageRows = computed(() => filtered.value.slice((page.value - 1) * pageSize.value, page.value * pageSize.value));
watch([search, pageSize], () => { page.value = 1; });
function sort(key: string) { descending.value = sortKey.value === key ? !descending.value : false; sortKey.value = key; page.value = 1; }

async function loadResource(resourceId: string, field: string) {
  const rows: any[] = [];
  for (let offset = 0; ; offset += 100) {
    const answer = await callAdminForthApi({ path: '/get_resource_data', method: 'POST', body: { source: 'list', resourceId, limit: 100, offset, filters: [], sort: [{ field, direction: 'asc' }] } });
    if (!answer || answer.error) throw new Error(answer?.error || `Could not read ${resourceId}.`);
    rows.push(...answer.data);
    if (answer.data.length < 100) return rows;
  }
}
async function reload() {
  loading.value = true;
  error.value = '';
  roleError.value = '';
  rolesReady.value = false;
  try {
    const results = await Promise.allSettled([
      loadResource('admin_users', 'email'),
      can(session.value, 'admin_roles:list') ? loadResource('admin_roles', 'name') : Promise.reject(new Error('Your role cannot read role grants.')),
    ]);
    if (results[0].status === 'fulfilled') users.value = results[0].value;
    else throw results[0].reason;
    if (results[1].status === 'fulfilled') { roles.value = results[1].value; rolesReady.value = true; }
    else { roles.value = []; roleError.value = results[1].reason instanceof Error ? results[1].reason.message : 'Role grants could not be read.'; }
    page.value = Math.min(page.value, pages.value);
  } catch (cause) { error.value = cause instanceof Error ? cause.message : 'Users could not be read.'; }
  finally { loading.value = false; }
}

function closeOtherMenus(event: Event) {
  const current = event.target as HTMLDetailsElement;
  if (!current.open) return;
  document.querySelectorAll<HTMLDetailsElement>('.users-page details[open]').forEach(menu => { if (menu !== current) menu.open = false; });
  const box = current.getBoundingClientRect();
  const menu = current.querySelector<HTMLElement>('.action-menu');
  if (menu) {
    menu.style.left = `${Math.max(8, box.right - 230)}px`;
    menu.style.top = `${Math.min(box.bottom + 3, window.innerHeight - menu.offsetHeight - 8)}px`;
  }
}
const deleteDialog = ref<{ open(): void; close(): void }>();
const deletingUser = ref<User | null>(null);
const confirmation = ref('');
const deleting = ref(false);
const deleteError = ref('');
function requestDelete(user: User, event: Event) {
  (event.target as HTMLElement).closest('details')?.removeAttribute('open');
  deletingUser.value = user;
  confirmation.value = '';
  deleteError.value = '';
  deleteDialog.value?.open();
}
async function removeUser() {
  const user = deletingUser.value;
  if (!user || deleting.value || confirmation.value !== user.email) return;
  deleting.value = true;
  deleteError.value = '';
  try {
    // The normal resource door rechecks grants, lockout prevention and audit hooks.
    const answer = await callAdminForthApi({ path: '/delete_record', method: 'POST', body: { resourceId: 'admin_users', primaryKey: user.id } });
    if (!answer?.ok) throw new Error(answer?.error || 'The account was not deleted.');
    notice.value = `${user.email} was deleted.`;
    deleting.value = false;
    deleteDialog.value?.close();
    await reload();
  } catch (cause) { deleteError.value = cause instanceof Error ? cause.message : 'The account was not deleted.'; }
  finally { deleting.value = false; }
}
const deleteButtons = computed(() => [
  { label: 'Cancel', options: { variant: 'secondary', disabled: deleting.value }, onclick: () => deleteDialog.value?.close() },
  { label: 'Delete user', options: { variant: 'danger', disabled: deleting.value || confirmation.value !== deletingUser.value?.email, 'aria-disabled': deleting.value || confirmation.value !== deletingUser.value?.email, loader: deleting.value }, onclick: () => void removeUser() },
]);
onMounted(() => void reload());
</script>

<style scoped>
.users-page{padding:18px 24px 24px;font-size:13px}.page-heading,.heading-actions,.table-footer,.table-footer>div{display:flex;align-items:center;gap:12px}.page-heading{justify-content:space-between;align-items:flex-start;margin-bottom:16px}.page-heading h1{font-size:20px;font-weight:600;letter-spacing:-.01em;margin:0 0 4px}.page-heading p,.guidance p,.muted,small{color:#9AA7B4}.page-heading p{margin:0}.search input,input,select{border:1px solid #38475A;border-radius:4px;background:#151C23;color:#E9EEF4;padding:7px 10px;font:inherit}.search input{width:230px}.primary-button{display:inline-flex;align-items:center;min-height:34px;padding:0 12px;border-radius:4px;background:#6BA6FF;color:#0B1015;font-weight:600;white-space:nowrap}.guidance{padding:10px 12px;border:1px solid #2C3742;border-left:3px solid #66737F;border-radius:4px;background:#151C23;margin-bottom:16px}.guidance strong{font-weight:500}.guidance p{margin:3px 0 0;font-size:12px}.message{margin:12px 0}.table-wrap{overflow:auto;border:1px solid #2C3742;border-radius:6px;background:#151C23}table{width:100%;border-collapse:collapse;text-align:left;white-space:nowrap}thead{background:#1C242D}th{height:34px;padding:0 12px;border-bottom:1px solid #2C3742;color:#9AA7B4;font-size:12px;font-weight:600;text-transform:uppercase;letter-spacing:.04em}th button{width:100%;text-align:inherit;height:34px}th button span{margin-left:4px}td{height:48px;padding:6px 12px;border-bottom:1px solid #212B35}tbody tr:last-child td{border-bottom:0}tbody tr:hover{background:#18212A}td a{color:#6BA6FF}small{display:block;font-size:12px}.mono{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-variant-numeric:tabular-nums}.numeric{text-align:right}.you-badge{margin-left:8px;border:1px solid #38475A;background:#1C242D;border-radius:99px;color:#9AA7B4;padding:1px 7px;font-size:12px}.grant-track{width:96px;height:3px;margin:4px 0 0 auto;background:#212B35;border-radius:2px}.grant-track span{display:block;height:100%;background:#66737F;border-radius:2px}.row-actions{position:relative;text-align:right;width:60px}.row-actions summary{cursor:pointer;list-style:none;width:32px;height:28px;display:inline-flex;align-items:center;justify-content:center;border-radius:4px}.row-actions summary::-webkit-details-marker{display:none}.row-actions summary:hover,.row-actions details[open] summary{background:#243140}.action-menu{position:fixed;z-index:10;width:230px;text-align:left;background:#1C242D;border:1px solid #38475A;border-radius:6px;box-shadow:0 8px 24px #0006;padding:5px}.action-menu a,.action-menu button,.action-menu p{display:block;padding:8px;width:100%;text-align:left;white-space:normal}.action-menu a{color:#E9EEF4}.action-menu a:hover,.action-menu button:hover{background:#243140}.action-menu p{font-size:12px}.last-admin{display:block;white-space:normal;min-width:110px;font-size:11px;color:#9AA7B4}.empty{height:100px;text-align:center;color:#9AA7B4}.table-footer{justify-content:space-between;padding:14px 0;color:#9AA7B4;font-size:12px}.table-footer button{border:1px solid #38475A;border-radius:4px;width:28px;height:28px}.table-footer button:disabled{opacity:.35}.table-footer label{display:flex;align-items:center;gap:8px}.delete-body{display:grid;gap:12px}.delete-body p{font-size:13px}.delete-body label{font-size:13px;font-weight:500}a:focus-visible,button:focus-visible,input:focus-visible,select:focus-visible,summary:focus-visible{outline:2px solid #6BA6FF;outline-offset:3px}@media(max-width:900px){.page-heading{flex-direction:column}.heading-actions{width:100%;flex-wrap:wrap}.search{flex:1}.search input{width:100%}.table-footer{align-items:flex-start;flex-direction:column}}@media(max-width:600px){.users-page{padding:16px}.table-footer>div{flex-wrap:wrap}}
</style>
