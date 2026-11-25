import { defineComponent, h } from 'vue'
import { useData } from 'vitepress'
import DefaultTheme from 'vitepress/theme-without-fonts'
import StatusRail from './StatusRail.vue'
import { useCopyReport } from './copy.js'
import '../../.generated/tokens.css'
import './style.css'

// The console's mark, inline so it takes the accent colour.
const Layout = defineComponent(() => {
  const { theme } = useData()
  return () =>
    h(DefaultTheme.Layout, null, {
      'nav-bar-title-before': () => h('span', { class: 'fl-mark', innerHTML: theme.value.mark }),
    })
})

export default {
  extends: DefaultTheme,
  Layout,
  enhanceApp({ app }) {
    app.component('StatusRail', StatusRail)
    useCopyReport()
  },
}
