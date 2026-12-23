// Global CSS enters here: AdminForth imports this into App.vue, after Tailwind, so it wins specificity ties.
// The app is typed by hand because vue is a dependency of the SPA, not of this package.
import "./console.css";
import { CONSOLE_BASE_URL } from "./shared/consoleUrl.js";

type Route = { name?: string; path: string; query: Record<string, unknown>; hash: string };
type ConsoleApp = {
  config: {
    globalProperties: {
      $router: {
        resolve(location: { path: string }): { name?: string };
        getRoutes(): { name?: string; meta: Record<string, unknown> }[];
        addRoute(route: { path: string; redirect: (to: Route) => Omit<Route, "name"> }): void;
        beforeEach(guard: (route: Route) => unknown): void;
        back(): void;
        replace(location: { path: string }): unknown;
        currentRoute: { value: { path: string } };
      };
    };
  };
};

export default function addCustomUses(app: ConsoleApp): void {
  const router = app.config.globalProperties.$router;
  // The vendor's login route sets no sidebarAndHeader, so its shell would fetch the menu and redirect a visitor.
  const login = router.getRoutes().find((route) => route.name === "login");
  if (login) login.meta.sidebarAndHeader = "none";
  // A console link in the assistant's answer reaches the router with the base in it, which the router adds itself.
  router.addRoute({
    path: `${CONSOLE_BASE_URL}/:rest(.*)*`,
    redirect: (to) => ({ path: to.path.slice(CONSOLE_BASE_URL.length) || "/", query: to.query, hash: to.hash }),
  });
  // Breadcrumbs and Save/Cancel use named routes; re-resolve by path so they land on the custom renderers.
  router.beforeEach((to) => {
    if (to.name !== "resource-list" && to.name !== "resource-show") return;
    if (router.resolve({ path: to.path }).name !== to.name) {
      return { path: to.path, query: to.query, hash: to.hash, replace: true };
    }
  });
  // AdminForth's create form takes its fields from the link and locks them, an account's role too: no page here does.
  router.beforeEach((to) => {
    if (to.name !== "resource-create" || !("values" in to.query || "readonlyColumns" in to.query)) return;
    const { values: _values, readonlyColumns: _locked, ...query } = to.query;
    return { path: to.path, query, hash: to.hash, replace: true };
  });
  // A deep link has no console page behind it: Back, and the vendor's refusal of a view the role may not open, replace it
  // with the page's list (its No access when the list is closed too), not leave the console for a blank page.
  const back = router.back.bind(router);
  router.back = () => {
    if (window.history.state?.back) return back();
    void router.replace({ path: router.currentRoute.value.path.match(/^\/resource\/[^/]+/)?.[0] ?? "/" });
  };
}
