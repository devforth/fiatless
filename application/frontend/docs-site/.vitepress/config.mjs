import { readFileSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { defineConfig } from 'vitepress'
import {
  ALERT_PAGES,
  allFacts,
  apiPages,
  assertSearchIndex,
  copyDownloads,
  downloadLinks,
  isGenerated,
  isOperatorPage,
  loadInputs,
  mergedSpec,
  siteRoot,
} from './gen.mjs'
import { factsPlugin, identifierPlugin, knownIdentifiers } from './markdown.mjs'
import { FAMILIES, buildRails } from './rails.mjs'
import { markSvg, shikiThemes } from './tokens.mjs'

const inputs = loadInputs()
const openapi = mergedSpec(inputs.spec, inputs.catalog)
const assets = join(siteRoot, '../admin-app/custom/assets')
// GitHub Pages serves the site under /fiatless/ (.github/workflows/docs.yml).
const base = process.env.DOCS_BASE || '/'

// The landing: DOCS_SITE_URL; without it a build links the docs root, never the local preview's landing.
export const siteUrl = (env) => env.DOCS_SITE_URL || (env.NODE_ENV === 'production' ? '/' : 'http://127.0.0.1:28808/')
export const SITE_URL = siteUrl(process.env)
export const REPO_URL = 'https://github.com/devforth/fiatless'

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

// Every operator page, stubs included, so a lane that writes one never edits this file.
const operate = [
  {
    text: 'Start',
    items: [
      { text: 'Overview', link: '/operate/' },
      { text: 'Requirements and costs', link: '/operate/requirements' },
      { text: 'Architecture', link: '/operate/architecture/' },
    ],
  },
  {
    text: 'Connect',
    items: [
      { text: 'Database', link: '/operate/connect/database' },
      { text: 'Secrets', link: '/operate/connect/secrets' },
      { text: 'TLS and the proxy', link: '/operate/connect/tls-proxy' },
      { text: 'Monitoring', link: '/operate/connect/monitoring' },
      { text: 'Nodes', link: '/operate/connect/nodes' },
      { text: 'EVM nodes', link: '/operate/connect/evm-nodes' },
      { text: 'Tron', link: '/operate/connect/tron' },
      { text: 'Bitcoin, Solana and XRPL', link: '/operate/connect/bitcoin-solana-xrpl' },
      { text: 'Rates', link: '/operate/connect/rates' },
      { text: 'Optional services', link: '/operate/connect/optional-services' },
    ],
  },
  {
    text: 'Install',
    items: [
      { text: 'Build the images', link: '/operate/install/build-images' },
      { text: 'Configuration', link: '/operate/install/configuration' },
      { text: 'Deploy', link: '/operate/install/deploy' },
      { text: 'Launch checklist', link: '/operate/install/launch-checklist' },
      { text: 'Testnet', link: '/operate/install/testnet' },
    ],
  },
  {
    text: 'Run',
    items: [
      { text: 'Tokens', link: '/operate/run/tokens' },
      { text: 'Payouts and sweeps', link: '/operate/run/money-lanes' },
      { text: 'Confirmation depths', link: '/operate/run/confirmation-depths' },
      { text: 'Access', link: '/operate/run/access' },
      { text: 'Backups and recovery', link: '/operate/run/backups-and-recovery' },
      { text: 'Releases', link: '/operate/run/releases' },
    ],
  },
  {
    text: 'Respond',
    items: [
      {
        text: 'Alerts',
        link: '/operate/alerts/',
        collapsed: true,
        items: Object.values(ALERT_PAGES).map((page) => ({ text: page.title, link: `/operate/alerts/${page.slug}` })),
      },
      { text: 'Halted scanner', link: '/operate/incidents/halted-scanner' },
      { text: 'Node outages', link: '/operate/incidents/node-outages' },
      { text: 'Compromise', link: '/operate/incidents/compromise' },
      { text: 'Troubleshooting', link: '/operate/troubleshooting' },
    ],
  },
  {
    text: 'Security',
    items: [
      { text: 'Security model', link: '/operate/security/' },
      { text: 'Custody', link: '/operate/security/custody' },
    ],
  },
  {
    text: 'Reference',
    items: [
      { text: 'Settings', link: '/operate/reference/settings' },
      { text: 'CLI', link: '/operate/reference/cli' },
      { text: 'Alerts', link: '/operate/reference/alerts' },
      { text: 'Metrics', link: '/operate/reference/metrics' },
      { text: 'HTTP API', link: '/operate/reference/http' },
      { text: 'Database map', link: '/operate/reference/database' },
    ],
  },
]

export default defineConfig({
  base,
  title: 'Fiatless Docs',
  description: 'Take crypto payments and send payouts from your own Fiatless install.',
  cleanUrls: true,
  // Exactly the downloads, which are no pages; any other dead link still fails the build.
  ignoreDeadLinks: downloadLinks,
  appearance: 'force-auto',
  head: [['link', { rel: 'icon', type: 'image/svg+xml', href: `${base}favicon.svg` }]],
  markdown: {
    theme: shikiThemes(),
    container: { warningLabel: 'Warning', dangerLabel: 'Danger' },
    config(md) {
      md.use(factsPlugin, allFacts(inputs))
      md.use(identifierPlugin, { ...knownIdentifiers(inputs), skip: (path) => isGenerated(path) || isOperatorPage(path) })
      // Inline code shows its text as written: Vue would read a {{tx_id}} there as an expression and print nothing.
      const inline = md.renderer.rules.code_inline
      md.renderer.rules.code_inline = (tokens, idx, ...rest) => {
        tokens[idx].attrSet('v-pre', '')
        return inline(tokens, idx, ...rest)
      }
    },
  },
  themeConfig: {
    mark: markSvg(readFileSync(join(assets, 'logo-mark.svg'), 'utf8')),
    rails: buildRails(inputs),
    nav: [
      { text: 'Guides', link: '/', activeMatch: '^/(?!api/|operate/)' },
      { text: 'Operators', link: '/operate/', activeMatch: '^/operate/' },
      { text: 'API reference', link: '/api/', activeMatch: '^/api/' },
      // A full page load: the landing is no page of this site.
      { text: 'Home', link: SITE_URL, target: '_self', noIcon: true },
      { text: 'GitHub', link: REPO_URL },
    ],
    sidebar: { '/api/': reference, '/operate/': operate, '/': guides },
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
    copyDownloads(outDir)
    await assertSearchIndex(outDir)
  },
})
