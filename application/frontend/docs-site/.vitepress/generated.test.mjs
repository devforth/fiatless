import assert from 'node:assert/strict'
import { existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import test from 'node:test'
import { loadInputs, render, siteRoot } from './gen.mjs'

// The pages gen.mjs writes are committed, so a page read on GitHub is the page the site serves. What root holds against
// what the generator writes now: pages that differ or are missing, and pages in its own folders it no longer writes.
function drift(root, files) {
  const pages = Object.keys(files).filter((path) => !path.startsWith('.generated/'))
  const stale = pages.filter((path) => !existsSync(join(root, path)) || readFileSync(join(root, path), 'utf8') !== files[path])
  const orphans = ['api', 'webhooks/events']
    .flatMap((dir) => (existsSync(join(root, dir)) ? readdirSync(join(root, dir)).map((name) => `${dir}/${name}`) : []))
    .filter((path) => !pages.includes(path))
  return { pages: pages.length, stale, orphans }
}

test('the committed generated pages are what the generator writes from the contracts now', () => {
  const found = drift(siteRoot, render(loadInputs()))
  assert.ok(found.pages >= 15, `the generator wrote ${found.pages} pages`)
  assert.deepEqual({ stale: found.stale, orphans: found.orphans }, { stale: [], orphans: [] },
    'run npm run gen in application/frontend/docs-site and commit what it writes')
})

test('a page that differs, one missing and one the generator no longer writes are each named', () => {
  const files = render(loadInputs(join(siteRoot, '.vitepress/fixtures')))
  const root = mkdtempSync(join(tmpdir(), 'docs-drift-'))
  for (const [path, text] of Object.entries(files)) {
    mkdirSync(dirname(join(root, path)), { recursive: true })
    writeFileSync(join(root, path), text)
  }
  assert.deepEqual([drift(root, files).stale, drift(root, files).orphans], [[], []])
  writeFileSync(join(root, 'api/wallets.md'), `${files['api/wallets.md']}edited by hand\n`)
  rmSync(join(root, 'operate/reference/cli.md'))
  writeFileSync(join(root, 'api/retired.md'), '# Retired\n')
  const found = drift(root, files)
  assert.deepEqual([found.stale, found.orphans], [['api/wallets.md', 'operate/reference/cli.md'], ['api/retired.md']])
})
