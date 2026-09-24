import assert from 'node:assert/strict'
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import { after, test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { createMarkdownRenderer, disposeMdItInstance } from 'vitepress'
import { parse } from 'yaml'
import { CANVAS, CANVAS_LIGHT } from '../../admin-app/theme.ts'
import { assertSearchIndex, isGenerated, loadInputs, mergedSpec, render, siteRoot } from './gen.mjs'
import { factsPlugin, identifierPlugin, knownIdentifiers } from './markdown.mjs'
import { buildRails, railFor } from './rails.mjs'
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

test('admin operations never reach a page, and each event example is its catalog example', () => {
  const { catalog } = inputs()
  const files = render(inputs())
  assert.ok(!Object.values(files).some((text) => text.includes('getMetrics') || text.includes('admin:')))
  for (const [type, item] of Object.entries(catalog.webhooks)) {
    const example = item.post.requestBody.content['application/json'].example
    assert.deepEqual(JSON.parse(files[`.generated/events/${type}.json`]), example, type)
  }
})

test('an event family without a page, or an event without an example, fails', () => {
  const stray = inputs()
  stray.catalog.webhooks['sweep.reorg_detected'] = stray.catalog.webhooks['withdrawal.queued']
  assert.throws(() => render(stray), /event sweep\.reorg_detected: no page for the event family "sweep"/)
  const bare = inputs()
  delete bare.catalog.webhooks['withdrawal.failed'].post.requestBody.content['application/json'].example
  assert.throws(() => render(bare), /event withdrawal\.failed has no example/)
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

test('a missing catalog or facts.json falls back to its fixture, loudly', (t) => {
  const dir = tempDir()
  copyFileSync(join(fixtures, 'fiatless-v1.yaml'), join(dir, 'fiatless-v1.yaml'))
  const warn = t.mock.method(console, 'warn', () => {})
  const loaded = loadInputs(dir)
  assert.deepEqual(loaded.facts, inputs().facts)
  const said = warn.mock.calls.map((call) => call.arguments[0]).join('')
  assert.match(said, /fiatless-v1-webhooks\.yaml is missing[\s\S]*Do not publish this site/)
  assert.match(said, /facts\.json is missing/)
})

test('{{ facts.key }} becomes its value, and a key facts.json lacks fails the page', async () => {
  assert.match(await page('a.md', 'Answer within {{ facts.webhook_timeout_s }} s.'), /Answer within 10 s\./)
  await assert.rejects(page('b.md', 'Wait {{ facts.webhook_timeout }} s.'), /b\.md: \{\{ facts\.webhook_timeout \}\} names no number or string/)
  await assert.rejects(page('c.md', '{{ facts.wallet_transitions }}'), /c\.md: \{\{ facts\.wallet_transitions \}\} names no number or string/)
  await assert.rejects(page('d.md', '{{ facts["idempotency_ttl_h"] }}'), /d\.md: .* names no number or string/)
})

test('a backticked identifier must be a name the contracts define', async () => {
  const known = [
    'createWallet', 'external_id', 'page.next_cursor', 'cursor', 'withdrawal.failed', 'queued', 'reconciliation_required',
    'resource_conflict', 'wallets:write', 'idempotency_ttl_h', 'insufficient_balance', 'null',
  ]
  await page('ok.md', known.map((name) => `\`${name}\``).join(' '))
  await page('shapes.md', '`202` `X-Request-ID` `status: "queued"` `$FIATLESS_URL` `2xx`')
  await page('api/wallets.md', '`anything_generated`')
  await assert.rejects(
    page('bad.md', 'Call `createWalet`, then wait for `withdrawl.failed` and `page.next_cursors`.'),
    /bad\.md: `createWalet`, `withdrawl\.failed`, `page\.next_cursors` is not an operationId, field, event type, error code or enum value/,
  )
})

test('the rails draw the spec enum, facts.json edges and catalog events', () => {
  const rails = buildRails(inputs())
  const shape = (family) => rails[family].states.map((s) => `${s.kind} ${s.name}${s.settled ? ' settled' : ''}`)
  assert.deepEqual(shape('withdrawal'), [
    'step queued', 'step signing', 'step broadcast', 'step confirming',
    'final confirmed settled', 'final failed', 'overlay reconciliation_required',
  ])
  assert.deepEqual(rails.withdrawal.back, [{ to: 'queued', from: ['signing', 'broadcast'] }])
  assert.deepEqual(rails.withdrawal.notes, [{ text: 'Retries ran out: sent as', event: 'withdrawal.attempts_exhausted' }])
  assert.equal(rails.withdrawal.states.at(-1).note, 'After a reorg')
  assert.deepEqual(shape('wallet'), ['step queued', 'step allocating', 'final active settled', 'final failed'])
  assert.deepEqual(rails.wallet.back, [{ to: 'queued', from: ['allocating'] }])
  assert.deepEqual(shape('transaction'), ['step detected', 'step confirming', 'step confirmed', 'step reverted'])
  assert.deepEqual(rails.transaction.states.map((s) => s.events.length), [0, 0, 1, 1])
})

test('a rail naming a state or event the contracts lack fails', () => {
  const noEvent = inputs()
  delete noEvent.catalog.webhooks['withdrawal.attempts_exhausted']
  assert.throws(() => buildRails(noEvent), /withdrawal rail: unknown event withdrawal\.attempts_exhausted, not in the event catalog/)

  const noState = inputs()
  noState.spec.components.schemas.WithdrawalStatus.enum.pop()
  assert.throws(() => buildRails(noState), /withdrawal rail: unknown state reconciliation_required, not in WithdrawalStatus/)

  const shapeless = inputs()
  shapeless.facts.wallet_transitions = [{ from: 'queued', to: 'allocating' }]
  assert.throws(() => buildRails(shapeless), /facts\.json: wallet_transitions is missing or malformed/)

  const hidden = inputs()
  hidden.facts.withdrawal_transitions = [['queued', 'cancelled']]
  assert.throws(() => buildRails(hidden), /withdrawal rail: facts\.json has no transitions between WithdrawalStatus values/)

  const unsettled = inputs()
  unsettled.facts.withdrawal_final = ['failed']
  assert.throws(() => buildRails(unsettled), /withdrawal rail: confirmed is not final in facts\.json/)

  const moving = inputs()
  moving.facts.withdrawal_transitions.push(['confirming', 'reconciliation_required'])
  assert.throws(() => buildRails(moving), /withdrawal rail: reconciliation_required moves in facts\.json, so it is not an overlay/)
})

test('StatusRail refuses an unknown family or state, naming the page', () => {
  const rails = buildRails(inputs())
  assert.equal(railFor(rails, 'withdrawal', 'queued', 'payouts.md'), rails.withdrawal)
  assert.equal(railFor(rails, 'withdrawal', 'reconciliation_required'), rails.withdrawal)
  assert.throws(() => railFor(rails, 'payout', undefined, 'payouts.md'), /payouts\.md: StatusRail has unknown family "payout", expected wallet, transaction, withdrawal/)
  assert.throws(() => railFor(rails, 'wallet', 'queud', 'quickstart.md'), /quickstart\.md: StatusRail has unknown state "queud" for family "wallet"/)
})

test('the tokens are the console values, and one below its contrast floor fails', () => {
  const css = tokensCss()
  assert.match(css, new RegExp(`:root \\{[^}]*--vp-c-brand-1: ${CANVAS_LIGHT.interactive};`))
  assert.match(css, new RegExp(`\\.dark \\{[^}]*--vp-c-brand-1: ${CANVAS.interactive};[^}]*--vp-sidebar-bg-color: ${CANVAS.shell};`))
  assert.match(css, /@media \(prefers-contrast: more\) \{\n:root \{\n {2}--vp-c-text-2: #111A22;/)
  assert.throws(() => palette({ ...CANVAS, tertiaryText: '#4A5560' }), /dark text3 on bg is 2\.\d\d:1, below 4\.5:1/)
  assert.throws(() => palette(CANVAS, { ...CANVAS_LIGHT, fieldEdge: '#C6CFD9' }), /light fieldEdge on bg is 1\.\d\d:1, below 3:1/)
  assert.throws(() => palette({ ...CANVAS, primaryText: undefined }), /token dark\.text1 is undefined: admin-app\/theme\.ts changed/)
})

test('the code themes use three tones of text and nothing else', () => {
  const { light, dark } = shikiThemes()
  const tones = (theme) => [...new Set(theme.settings.map((s) => s.settings.foreground))]
  assert.deepEqual(tones(light), [CANVAS_LIGHT.primaryText, CANVAS_LIGHT.tertiaryText, CANVAS_LIGHT.secondaryText])
  assert.deepEqual(tones(dark), [CANVAS.primaryText, CANVAS.tertiaryText, CANVAS.secondaryText])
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

test('the search index check passes on both sections and names a missing one', async () => {
  const outDir = tempDir()
  const index = (ids) => {
    mkdirSync(join(outDir, 'assets/chunks'), { recursive: true })
    const json = JSON.stringify({ documentIds: Object.fromEntries(ids.map((id, i) => [i, id])) })
    writeFileSync(join(outDir, 'assets/chunks/@localSearchIndexroot.test.js'), `var e=\`${json}\`;export{e as default};`)
  }
  index(['/api/wallets#createWallet', '/webhooks/events/withdrawal#withdrawal.failed'])
  await assertSearchIndex(outDir)
  await assert.rejects(assertSearchIndex(tempDir()), /the search index has no section \/api\/wallets#createWallet, \/webhooks\/events\/withdrawal#withdrawal\.failed/)
  const second = tempDir()
  mkdirSync(join(second, 'assets/chunks'), { recursive: true })
  writeFileSync(join(second, 'assets/chunks/@localSearchIndexroot.a.js'), `export default ${JSON.stringify(JSON.stringify({ documentIds: { 0: '/api/wallets#createWallet' } }))}`)
  await assert.rejects(assertSearchIndex(second), /the search index has no section \/webhooks\/events\/withdrawal#withdrawal\.failed$/)
})
