// The console's one door to global CSS.
//
// AdminForth imports this module into the SPA's App.vue
// (codeInjector.js:665-674), which is where the stylesheet has to land: the
// <style> that `customHeadItems` injects sits ABOVE Vite's own stylesheet link
// in index.html and therefore loses every specificity tie to a Tailwind
// utility. An import from inside the app does not.
//
// `_app: unknown` rather than Vue's App type on purpose — `vue` is not a
// dependency of this package, only of the SPA that consumes it, and the root
// tsconfig is strict.
import "./console.css";

type Route = { name?: string; path: string; query: Record<string, unknown>; hash: string };
type ConsoleApp = { config: { globalProperties: { $router: {
  resolve(location: { path: string }): { name?: string };
  getRoutes(): { name?: string; meta: Record<string, unknown> }[];
  beforeEach(guard: (route: Route) => unknown): void;
} } } };

export default function addCustomUses(app: ConsoleApp): void {
  const router = app.config.globalProperties.$router;
  // The vendor login route still uses legacy customLayout metadata. Its
  // current shell reads sidebarAndHeader, including during reauthentication.
  const login = router.getRoutes().find((route) => route.name === 'login');
  if (login) login.meta.sidebarAndHeader = 'none';
  // Native breadcrumbs and Save/Cancel use named resource routes. Resolve
  // their URL again so they return to the custom list/detail renderer too.
  router.beforeEach((to) => {
    if (to.name !== 'resource-list' && to.name !== 'resource-show') return;
    if (router.resolve({ path: to.path }).name !== to.name) {
      return { path: to.path, query: to.query, hash: to.hash, replace: true };
    }
  });
}
