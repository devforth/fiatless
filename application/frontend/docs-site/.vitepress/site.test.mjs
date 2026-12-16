import assert from 'node:assert/strict'
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { basename, dirname, join } from 'node:path'
import { after, test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { createMarkdownRenderer, disposeMdItInstance } from 'vitepress'
import { parse } from 'yaml'
import { CANVAS, CANVAS_LIGHT } from '../../admin-app/src/theme.ts'
import {
  DOWNLOADS,
  INPUTS,
  allFacts,
  assertSearchIndex,
  copyDownloads,
  isGenerated,
  isOperatorPage,
  loadInputs,
  mergedSpec,
  render,
  siteRoot,
} from './gen.mjs'
import { factsPlugin, identifierPlugin, knownIdentifiers } from './markdown.mjs'
import { buildRails, railFor } from './rails.mjs'
import { copyCode } from './theme/copy.js'
import { markSvg, palette, shikiThemes, tokensCss } from './tokens.mjs'

const fixtures = fileURLToPath(new URL('fixtures/', import.meta.url))
const expected = join(fixtures, 'expected')
const inputs = () => loadInputs(fixtures)
const tempDir = () => mkdtempSync(join(tmpdir(), 'docs-site-'))

const data = inputs()
const md = await createMarkdownRenderer(siteRoot, {
  config(md) {
    md.use(factsPlugin, data.facts)
    md.use(identifierPlugin, { ...knownIdentifiers(data), skip: isGenerated })
  },
})
after(() => disposeMdItInstance())
const page = (relativePath, src) => md.renderAsync(src, { path: join(siteRoot, relativePath), relativePath })

test('the fixture spec and catalog render the expected Markdown', () => {
  const files = render(inputs())
  const pages = Object.keys(files).filter((path) => path.endsWith('.md')).sort()
  if (process.env.UPDATE_EXPECTED) {
    for (const path of pages) {
      mkdirSync(dirname(join(expected, path)), { recursive: true })
      writeFileSync(join(expected, path), files[path])
    }
  }
  const stored = readdirSync(expected, { recursive: true }).filter((path) => path.endsWith('.md')).sort()
  assert.deepEqual(pages, stored)
  for (const path of pages) assert.equal(files[path], readFileSync(join(expected, path), 'utf8'), path)
})

test('admin operations never reach a merchant page, and each event example is its catalog example', () => {
  const { catalog } = inputs()
  const files = render(inputs())
  const merchant = Object.entries(files).filter(([path]) => !isOperatorPage(path))
  assert.ok(!merchant.some(([, text]) => text.includes('getMetrics') || text.includes('admin:')))
  assert.match(files['operate/reference/http.md'], /scope `admin:metrics`/)
  for (const [type, item] of Object.entries(catalog.webhooks)) {
    const media = item.post.requestBody.content['application/json']
    const example = media.example ?? Object.values(media.examples)[0].value
    assert.deepEqual(JSON.parse(files[`.generated/events/${type}.json`]), example, type)
  }
})

// Every account on the host reads curl's command line, where the shell would expand an admin key.
test('the operator reference has curl read the key by name', () => {
  const http = render(inputs())['operate/reference/http.md']
  assert.doesNotMatch(http, /\$FIATLESS_KEY/)
  assert.match(http, /--variable %FIATLESS_KEY --expand-header 'Authorization: Bearer \{\{FIATLESS_KEY\}\}'/)
})

test('an event family without a page, or an event without an example, fails', () => {
  const stray = inputs()
  stray.catalog.webhooks['sweep.reorg_detected'] = stray.catalog.webhooks['payout.queued']
  assert.throws(() => render(stray), /event sweep\.reorg_detected: no page for the event family "sweep"/)
  const bare = inputs()
  delete bare.catalog.webhooks['payout.failed'].post.requestBody.content['application/json'].example
  assert.throws(() => render(bare), /event payout\.failed has no example/)
})

test('an event body may be a $ref, and its example may sit under examples', () => {
  const moved = inputs()
  const body = moved.catalog.webhooks['payout.failed'].post.requestBody
  const media = body.content['application/json']
  const { example } = media
  delete media.example
  media.examples = { failed: { value: example } }
  moved.catalog.components.requestBodies = { Failed: body }
  moved.catalog.webhooks['payout.failed'].post.requestBody = { $ref: '#/components/requestBodies/Failed' }
  assert.deepEqual(JSON.parse(render(moved)['.generated/events/payout.failed.json']), example)
  assert.ok(buildRails(moved).payout.states.find((s) => s.name === 'failed').events.includes('payout.failed'))
})

test('the merged spec keeps merchant operations, adds the catalog and drops what nothing uses', () => {
  const { spec, catalog } = inputs()
  const doc = parse(mergedSpec(spec, catalog))
  assert.deepEqual(Object.keys(doc.paths), ['/wallets', '/wallets/{id}', '/webhook-deliveries/{id}/replay'])
  assert.deepEqual(Object.keys(doc.webhooks), Object.keys(catalog.webhooks))
  assert.deepEqual(doc.tags.map((t) => t.name), ['Wallets', 'Webhooks'])
  assert.equal(doc.components.schemas.AdminOnly, undefined)
  assert.ok(doc.components.schemas.WithdrawalEventData)
  assert.equal(doc.webhooks['wallet.activated'].post.requestBody.content['application/json'].example.occurred_at, '2026-09-24T09:00:08Z')
})

test('a component the two files define differently fails the merge', () => {
  const { spec, catalog } = inputs()
  catalog.components.schemas.CursorPage = { type: 'string' }
  assert.throws(() => mergedSpec(spec, catalog), /components\.schemas\.CursorPage differs between fiatless-v1\.yaml and the event catalog/)
})

test('a missing input fails the build instead of borrowing a fixture', () => {
  const dir = tempDir()
  for (const name of Object.values(INPUTS).map((path) => basename(path))) {
    assert.throws(() => loadInputs(dir), { code: 'ENOENT', path: join(dir, name) })
    copyFileSync(join(fixtures, name), join(dir, name))
  }
  assert.deepEqual(loadInputs(dir), inputs())
})

test('operator facts join the merchant facts, and a name in both files fails', async () => {
  const merged = allFacts(inputs())
  assert.equal(merged.fail_payout_overdue_h, 1)
  assert.equal(merged.webhook_timeout_s, data.facts.webhook_timeout_s)
  const both = inputs()
  both.operator.facts.webhook_timeout_s = 9
  assert.throws(() => allFacts(both), /^Error: facts\.json and operator\.json both define webhook_timeout_s$/)
})

test('the generated pages link the contract files relatively, so GitHub resolves them as the site does', () => {
  const files = render(inputs())
  assert.match(files['operate/reference/alerts.md'], /\[alert-rules\.yml\]\(\.\.\/\.\.\/\.\.\/\.\.\/deploy\/alert-rules\.yml\)/)
  assert.match(files['operate/reference/settings.md'],
    /\[production\.env\.reference\]\(\.\.\/\.\.\/\.\.\/\.\.\/deploy\/production\/production\.env\.reference\)/)
  assert.match(files['api/index.md'], /\[openapi\.yaml\]\(\.\.\/openapi\.yaml\)/)
  const { spec, catalog } = inputs()
  assert.equal(files['openapi.yaml'], mergedSpec(spec, catalog))
})

test('every alert group needs its page, and a summary shows its labels by name', () => {
  const page = render(inputs())['operate/reference/alerts.md']
  // Relative, to the page's .md: the site and GitHub both resolve it.
  assert.match(page, /\[FiatlessTargetDown\]\(\.\.\/alerts\/readiness\.md#fiatlesstargetdown\)/)
  assert.match(page, /the replica `<instance>`\./)
  assert.match(page, /`<value>` is always one/)
  assert.doesNotMatch(page, /outbox_backlog/)
  const stray = inputs()
  stray.alertRules.groups.push({ name: 'fiatless-new', rules: [] })
  assert.throws(() => render(stray), /^Error: alert group fiatless-new has no page in ALERT_PAGES$/)
  const templated = inputs()
  templated.alertRules.groups[0].rules[0].annotations.summary = 'Value {{ humanize $value }}.'
  assert.throws(() => render(templated), /alert FiatlessTargetDown: its summary holds a template the page cannot show/)
})

test('the downloads are the repository files, each at its link', () => {
  const outDir = tempDir()
  copyDownloads(outDir)
  const served = readdirSync(join(outDir, 'operate/downloads')).sort()
  assert.deepEqual(served, Object.keys(DOWNLOADS).sort())
  assert.equal(
    readFileSync(join(outDir, 'operate/downloads/production.env.reference'), 'utf8'),
    readFileSync(join(siteRoot, '../../..', INPUTS.envReference), 'utf8'),
  )
})

test('a copy the browser refuses says Copy failed for longer, and a repeat is announced again', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  const button = () => {
    const classes = new Set(['copy'])
    const code = { querySelectorAll: () => [], innerHTML: '$ fiatless help\n\n', get textContent() { return this.innerHTML } }
    return {
      dataset: { copied: 'Copied' },
      classList: { add: (...n) => n.forEach((c) => classes.add(c)), remove: (...n) => n.forEach((c) => classes.delete(c)), toggle: (c, on) => (on ? classes.add(c) : classes.delete(c)) },
      classes,
      parentElement: { className: 'language-sh vp-adaptive-theme' },
      nextElementSibling: { nextElementSibling: { cloneNode: () => code } },
    }
  }
  const status = { textContent: '' }
  const written = []
  const allowed = { writeText: async (text) => written.push(text) }
  const refused = { writeText: async () => Promise.reject(new Error('NotAllowedError')) }

  const ok = button()
  assert.equal(await copyCode(ok, status, allowed), true)
  assert.deepEqual(written, ['fiatless help'])
  assert.deepEqual([ok.dataset.copied, [...ok.classes].sort(), status.textContent], ['Copied', ['copied', 'copy'], 'Copied'])
  t.mock.timers.tick(2000)
  assert.deepEqual([[...ok.classes], status.textContent], [['copy'], ''])

  const no = button()
  assert.equal(await copyCode(no, status, refused), false)
  assert.deepEqual([no.dataset.copied, [...no.classes].sort(), status.textContent], ['Copy failed', ['copied', 'copy', 'failed'], 'Copy failed'])
  // No clipboard at all, as on a plain http origin.
  assert.equal(await copyCode(no, status, undefined), false)
  assert.equal(status.textContent, 'Copy failed ')
  t.mock.timers.tick(7999)
  assert.ok(no.classes.has('failed'))
  t.mock.timers.tick(1)
  assert.deepEqual([[...no.classes], status.textContent], [['copy'], ''])
  await copyCode(no, status, allowed)
  assert.deepEqual([no.dataset.copied, no.classes.has('failed')], ['Copied', false])
})

test('spec prose may hold {{ }} only inside backticks', () => {
  const quoted = inputs()
  quoted.operatorSpec.paths['/coins'].get.description = 'One without `{{tx_id}}` gets it appended.'
  assert.match(render(quoted)['operate/reference/http.md'], /One without `\{\{tx_id\}\}` gets it appended\./)
  const bare = inputs()
  bare.operatorSpec.paths['/coins'].get.description = 'One without {{tx_id}} gets it appended.'
  assert.throws(() => render(bare), /spec prose holds \{\{ outside backticks, which the page would drop: One without \{\{tx_id\}\}/)
})

test('an error code without a description fails the build', () => {
  const bare = inputs()
  delete bare.spec.components.schemas.ErrorCode['x-enum-descriptions'].resource_conflict
  assert.throws(() => render(bare), /^Error: ErrorCode has no x-enum-descriptions for resource_conflict$/)
  const blank = inputs()
  blank.spec.components.schemas.ErrorCode['x-enum-descriptions'] = ['Malformed input.', ' ']
  assert.throws(() => render(blank), /ErrorCode has no x-enum-descriptions for resource_conflict$/)
})

test('{{ facts.key }} becomes its value, and a key facts.json lacks fails the page', async () => {
  assert.match(await page('a.md', 'Answer within {{ facts.webhook_timeout_s }} s.'), /Answer within 10 s\./)
  await assert.rejects(page('b.md', 'Wait {{ facts.webhook_timeout }} s.'), /b\.md: \{\{ facts\.webhook_timeout \}\} names no number or string/)
  await assert.rejects(page('c.md', '{{ facts.wallet_transitions }}'), /c\.md: \{\{ facts\.wallet_transitions \}\} names no number or string/)
  await assert.rejects(page('d.md', '{{ facts["idempotency_ttl_h"] }}'), /d\.md: .* names no number or string/)
})

test('a backticked identifier must be a name the contracts define', async () => {
  const known = [
    'createWallet', 'external_id', 'page.next_cursor', 'data.address', 'failure.code', 'cursor', 'payout.failed',
    'queued', 'reorged', 'resource_conflict', 'wallets:write', 'idempotency_ttl_h', 'insufficient_balance', 'null',
  ]
  await page('ok.md', known.map((name) => `\`${name}\``).join(' '))
  await page('shapes.md', '`202` `X-Request-ID` `status: "queued"` `$FIATLESS_URL` `2xx`')
  await page('api/wallets.md', '`anything_generated`')
  await assert.rejects(
    page('bad.md', 'Call `createWalet`, then wait for `withdrawl.failed` and `page.next_cursors`.'),
    /bad\.md: `createWalet`, `withdrawl\.failed`, `page\.next_cursors` is not an operationId, field, event type, error code or enum value/,
  )
})

test('property paths follow $ref, allOf, anyOf and array items, and end at a cycle', () => {
  const ref = (name) => ({ $ref: `#/components/schemas/${name}` })
  const spec = {
    components: {
      schemas: {
        Page: { type: 'object', properties: { data: { type: 'array', items: ref('Item') } } },
        Item: { allOf: [ref('Base'), { properties: { extra: { anyOf: [ref('Leaf'), { type: 'null' }] } } }] },
        Base: { type: 'object', properties: { id: { type: 'string' }, parent: ref('Item') } },
        Leaf: { type: 'object', properties: { note: { type: 'string' } } },
      },
    },
  }
  const { fields } = knownIdentifiers({ spec, catalog: {}, facts: {} })
  for (const path of ['data.id', 'data.parent', 'data.extra.note', 'extra.note']) assert.ok(fields.has(path), path)
  assert.ok(!fields.has('data.note'))
})

test('a dotted name must be a real property path, and facts.json lends no states', async () => {
  // Each part is a property somewhere, but no object holds external_id under page, or address under status.
  await assert.rejects(page('paths.md', '`page.external_id` `status.address`'), /paths\.md: `page\.external_id`, `status\.address` is not/)
  // The fixture's facts.json names cancelled; no public enum does.
  assert.ok(JSON.stringify(data.facts.withdrawal_transitions).includes('"cancelled"'))
  await assert.rejects(page('facts.md', 'A payout is never `cancelled`.'), /facts\.md: `cancelled` is not/)
})

test('the rails draw the spec enum, facts.json edges and catalog events', () => {
  const rails = buildRails(inputs())
  const shape = (family) => rails[family].states.map((s) => `${s.kind} ${s.name}${s.settled ? ' settled' : ''}`)
  assert.deepEqual(shape('payout'), [
    'step queued', 'step signing', 'step broadcast', 'step confirming',
    'final confirmed settled', 'final failed', 'overlay reorged',
  ])
  assert.deepEqual(rails.payout.back, [{ to: 'queued', from: ['signing', 'broadcast'] }])
  assert.equal(rails.payout.states.at(-1).note, 'After a reorg')
  assert.deepEqual(shape('transaction'), ['step detected', 'step confirming', 'step confirmed', 'step reverted'])
  assert.deepEqual(rails.transaction.states.map((s) => s.events.length), [0, 0, 1, 1])
  assert.deepEqual(rails.transaction.flips, [{ from: 'confirmed', to: 'reverted' }])
  assert.deepEqual(rails.payout.flips, [])
})

test('each state lists the events whose catalog example announces it', () => {
  const events = (family, from = inputs()) => Object.fromEntries(buildRails(from)[family].states.map((s) => [s.name, s.events]))
  // Every named example counts: payout.reorg_resolved announces either status the payout had.
  assert.deepEqual(events('payout'), {
    queued: ['payout.queued'],
    signing: ['payout.signing'],
    broadcast: ['payout.broadcast', 'payout.reorg_resolved'],
    confirming: ['payout.confirming', 'payout.reorg_resolved'],
    confirmed: ['payout.confirmed', 'payout.reconfirmed'],
    failed: ['payout.failed', 'payout.attempts_exhausted', 'payout.refailed'],
    reorged: ['payout.reorg_detected'],
  })
  const moved = inputs()
  moved.catalog.webhooks['payout.signing'].post.requestBody.content['application/json'].example.data.status = 'broadcast'
  assert.deepEqual(events('payout', moved).broadcast, ['payout.signing', 'payout.broadcast', 'payout.reorg_resolved'])
})

test('a family without states draws no rail, and its event page shows none', () => {
  assert.deepEqual(Object.keys(buildRails(inputs())), ['transaction', 'payout'])
  const files = render(inputs())
  assert.doesNotMatch(files['webhooks/events/wallet.md'], /StatusRail/)
  assert.match(files['webhooks/events/payout.md'], /<StatusRail family="payout" \/>/)
})

test('a rail naming a state or event the contracts lack fails', () => {
  const noState = inputs()
  noState.spec.components.schemas.PayoutStatus.enum.pop()
  assert.throws(() => buildRails(noState), /payout rail: unknown state reorged, not in PayoutStatus/)

  const shapeless = inputs()
  shapeless.facts.withdrawal_transitions = [{ from: 'queued', to: 'signing' }]
  assert.throws(() => buildRails(shapeless), /facts\.json: withdrawal_transitions is missing or malformed/)

  const hidden = inputs()
  hidden.facts.withdrawal_transitions = [['queued', 'cancelled']]
  assert.throws(() => buildRails(hidden), /payout rail: facts\.json has no transitions between PayoutStatus values/)

  const unsettled = inputs()
  unsettled.facts.withdrawal_final = ['failed']
  assert.throws(() => buildRails(unsettled), /payout rail: confirmed is not final in facts\.json/)

  const moving = inputs()
  moving.facts.withdrawal_transitions.push(['confirming', 'reorged'])
  assert.throws(() => buildRails(moving), /payout rail: reorged moves in facts\.json, so it is not an overlay/)

  const announcing = inputs()
  announcing.catalog.webhooks['payout.queued'].post.requestBody.content['application/json'].example.data.status = 'cancelled'
  assert.throws(() => buildRails(announcing), /^Error: payout rail: unknown state cancelled, not in PayoutStatus$/)

  const silent = inputs()
  delete silent.catalog.webhooks['payout.queued'].post.requestBody.content['application/json'].example
  assert.throws(() => buildRails(silent), /^Error: payout rail: event payout\.queued has no example in the catalog$/)

  // No event names reverted here, so only the hand-kept line can name it.
  const unflipped = inputs()
  delete unflipped.catalog.webhooks['transaction.reverted']
  unflipped.spec.components.schemas.TransactionStatus.enum.pop()
  assert.throws(() => buildRails(unflipped), /^Error: transaction rail: unknown state reverted, not in TransactionStatus$/)
})

test('StatusRail refuses an unknown family or state, naming the page', () => {
  const rails = buildRails(inputs())
  assert.equal(railFor(rails, 'payout', 'queued', 'payouts.md'), rails.payout)
  assert.equal(railFor(rails, 'payout', 'reorged'), rails.payout)
  assert.throws(() => railFor(rails, 'withdrawal', undefined, 'payouts.md'), /payouts\.md: StatusRail has unknown family "withdrawal", expected transaction, payout/)
  assert.throws(() => railFor(rails, 'wallet', undefined, 'quickstart.md'), /quickstart\.md: StatusRail has unknown family "wallet"/)
  assert.throws(() => railFor(rails, 'payout', 'queud', 'payouts.md'), /payouts\.md: StatusRail has unknown state "queud" for family "payout"/)
})

test('the tokens are the console values, and one below its contrast floor fails', () => {
  const css = tokensCss()
  assert.match(css, new RegExp(`:root \\{[^}]*--vp-c-brand-1: ${CANVAS_LIGHT.interactive};`))
  assert.match(css, new RegExp(`\\.dark \\{[^}]*--vp-c-brand-1: ${CANVAS.interactive};[^}]*--vp-sidebar-bg-color: ${CANVAS.shell};`))
  assert.match(css, /@media \(prefers-contrast: more\) \{\n:root \{\n {2}--vp-c-text-2: #111A22;/)
  assert.throws(() => palette({ ...CANVAS, tertiaryText: '#4A5560' }), /dark text3 on bg is 2\.\d\d:1, below 4\.5:1/)
  assert.throws(() => palette(CANVAS, { ...CANVAS_LIGHT, fieldEdge: '#C6CFD9' }), /light fieldEdge on bg is 1\.\d\d:1, below 3:1/)
  assert.throws(() => palette({ ...CANVAS, primaryText: undefined }), /token dark\.text1 is undefined: admin-app\/src\/theme\.ts changed/)
})

test('the code themes use the console text tones and nothing else', () => {
  const { light, dark } = shikiThemes()
  const tones = (theme) => [...new Set(theme.settings.map((s) => s.settings.foreground))]
  assert.deepEqual(tones(light), [CANVAS_LIGHT.primaryText, CANVAS_LIGHT.tertiaryText, CANVAS_LIGHT.secondaryText])
  // The S palette folds the dark faint text onto the dim one, so dark mode has two tones.
  assert.deepEqual(tones(dark), [...new Set([CANVAS.primaryText, CANVAS.tertiaryText, CANVAS.secondaryText])])
  assert.equal(light.settings[1].settings.fontStyle, 'italic')
})

test('the mark is the console file in currentColor, and a second fill fails', () => {
  const raw = readFileSync(join(siteRoot, '../admin-app/custom/assets/logo-mark.svg'), 'utf8')
  const mark = markSvg(raw)
  assert.match(mark, /^<svg aria-hidden="true" focusable="false" viewBox="0 0 32 32"/)
  assert.match(mark, /<g fill="currentColor">/)
  assert.doesNotMatch(mark, /#6BA6FF|<!--|<title>|aria-label/)
  assert.equal(mark.match(/<rect /g).length, 3)
  assert.throws(() => markSvg(raw.replace('<g fill="#6BA6FF">', '<g fill="#6BA6FF"><rect fill="#FFFFFF"/>')), /expected one hex fill to swap for currentColor, found 2/)
})

test('the search index check passes on every section and names a missing one', async () => {
  const outDir = tempDir()
  const index = (ids) => {
    mkdirSync(join(outDir, 'assets/chunks'), { recursive: true })
    const json = JSON.stringify({ documentIds: Object.fromEntries(ids.map((id, i) => [i, id])) })
    writeFileSync(join(outDir, 'assets/chunks/@localSearchIndexroot.test.js'), `var e=\`${json}\`;export{e as default};`)
  }
  index(['/api/wallets#createwallet', '/webhooks/events/payout#payout.failed', '/operate/reference/cli#recovery-begin'])
  await assertSearchIndex(outDir)
  await assert.rejects(
    assertSearchIndex(tempDir()),
    /the search index has no section \/api\/wallets#createwallet, \/webhooks\/events\/payout#payout\.failed, \/operate\/reference\/cli#recovery-begin/,
  )
  const second = tempDir()
  mkdirSync(join(second, 'assets/chunks'), { recursive: true })
  const ids = { 0: '/api/wallets#createwallet', 1: '/webhooks/events/payout#payout.failed' }
  writeFileSync(join(second, 'assets/chunks/@localSearchIndexroot.a.js'), `export default ${JSON.stringify(JSON.stringify({ documentIds: ids }))}`)
  await assert.rejects(assertSearchIndex(second), /the search index has no section \/operate\/reference\/cli#recovery-begin$/)
})
