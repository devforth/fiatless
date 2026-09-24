import assert from 'node:assert/strict'
import { join } from 'node:path'
import { after, test } from 'node:test'
import { createMarkdownRenderer, disposeMdItInstance } from 'vitepress'
import config from './config.mjs'
import { loadInputs, siteRoot } from './gen.mjs'

// The real config, on the real inputs: the checks the build runs are the ones the other tests prove.
const md = await createMarkdownRenderer(siteRoot, config.markdown)
after(() => disposeMdItInstance())
const page = (relativePath, src) => md.renderAsync(src, { path: join(siteRoot, relativePath), relativePath })

test('the site renders facts, refuses unknown names and highlights with the two-tone theme', async () => {
  const { facts } = loadInputs()
  assert.match(await page('a.md', 'Kept {{ facts.idempotency_ttl_h }} h.'), new RegExp(`Kept ${facts.idempotency_ttl_h} h\\.`))
  await assert.rejects(page('b.md', '{{ facts.nope }}'), /b\.md: \{\{ facts\.nope \}\} names no number or string/)
  await assert.rejects(page('c.md', 'Call `createWalet`.'), /c\.md: `createWalet` is not an operationId/)
  assert.match(await page('d.md', '```json\n{"a": 1}\n```'), /shiki-themes fiatless-light fiatless-dark/)
})

test('the config carries the rails and the mark, and drops the footer links', () => {
  const { themeConfig } = config
  assert.deepEqual(Object.keys(themeConfig.rails), ['wallet', 'transaction', 'withdrawal'])
  assert.match(themeConfig.mark, /fill="currentColor"/)
  assert.deepEqual(themeConfig.docFooter, { prev: false, next: false })
  assert.equal(config.appearance, 'force-auto')
})
