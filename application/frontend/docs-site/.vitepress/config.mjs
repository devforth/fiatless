import { readFileSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { defineConfig } from 'vitepress'
import { apiPages, assertSearchIndex, isGenerated, loadInputs, mergedSpec, siteRoot } from './gen.mjs'
import { factsPlugin, identifierPlugin, knownIdentifiers } from './markdown.mjs'
import { FAMILIES, buildRails } from './rails.mjs'
import { markSvg, shikiThemes } from './tokens.mjs'

const inputs = loadInputs()
const openapi = mergedSpec(inputs.spec, inputs.catalog)
const assets = join(siteRoot, '../admin-app/custom/assets')
const base = '/'

const guides = [
  {
    text: 'Start',
    items: [
      { text: 'Overview', link: '/' },
      { text: 'Quickstart', link: '/quickstart' },
      { text: 'API basics', link: '/api-basics' },
    ],
  },
  {
    text: 'Accept payments',
    items: [
      { text: 'Customer addresses', link: '/customer-addresses' },
      { text: 'Payments', link: '/payments' },
    ],
  },
  { text: 'Send payouts', items: [{ text: 'Payouts', link: '/payouts' }] },
  {
    text: 'Webhooks',
    items: [
      { text: 'Receive events', link: '/webhooks/' },
      { text: 'Verify signatures', link: '/webhooks/signatures' },
      ...Object.entries(FAMILIES).map(([family, f]) => ({ text: f.title, link: `/webhooks/events/${family}` })),
    ],
  },
  { text: 'Reference', items: [{ text: 'Networks and assets', link: '/networks-and-assets' }] },
]

const reference = [
  {
    text: 'API reference',
    items: [
      { text: 'Overview', link: '/api/' },
      ...apiPages(inputs.spec).map((page) => ({ text: page.tag, link: `/api/${page.slug}` })),
    ],
  },
]

export default defineConfig({
  base,
  title: 'Fiatless Docs',
  description: 'Take crypto payments and send payouts from your own Fiatless install.',
  cleanUrls: true,
  appearance: 'force-auto',
  head: [['link', { rel: 'icon', type: 'image/svg+xml', href: `${base}favicon.svg` }]],
  markdown: {
    theme: shikiThemes(),
    container: { warningLabel: 'Warning', dangerLabel: 'Danger' },
    config(md) {
      md.use(factsPlugin, inputs.facts)
      md.use(identifierPlugin, { ...knownIdentifiers(inputs), skip: isGenerated })
    },
  },
  themeConfig: {
    mark: markSvg(readFileSync(join(assets, 'logo-mark.svg'), 'utf8')),
    rails: buildRails(inputs),
    nav: [
      { text: 'Guides', link: '/', activeMatch: '^/(?!api/)' },
      { text: 'API reference', link: '/api/', activeMatch: '^/api/' },
    ],
    sidebar: { '/api/': reference, '/': guides },
    outline: { level: [2, 3], label: 'On this page' },
    docFooter: { prev: false, next: false },
    notFound: {
      title: 'Page not found',
      quote: 'This page does not exist. Search the docs, or start from the overview.',
      linkText: 'Go to the overview',
      linkLabel: 'Go to the overview',
    },
    search: {
      provider: 'local',
      options: {
        translations: { button: { buttonText: 'Search docs', buttonAriaLabel: 'Search docs' } },
        // The section anchored at the searched name, such as an operationId, comes first.
        miniSearch: { searchOptions: { boostDocument: (id, term) => (id.toLowerCase().endsWith(`#${term}`) ? 8 : 1) } },
      },
    },
  },
  vite: {
    // The console's favicon and mark, served as they are.
    publicDir: assets,
    plugins: [
      {
        name: 'fiatless-openapi',
        configureServer(server) {
          server.middlewares.use('/openapi.yaml', (_, res) => res.setHeader('Content-Type', 'application/yaml').end(openapi))
        },
      },
    ],
  },
  async buildEnd({ outDir }) {
    writeFileSync(join(outDir, 'openapi.yaml'), openapi)
    await assertSearchIndex(outDir)
  },
})
