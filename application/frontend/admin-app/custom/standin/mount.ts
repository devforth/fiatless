// Mounts a custom/ page in happy-dom: .vue files compile as the SPA's build compiles them, the SPA's own modules are the
// stand-ins tsconfig.vue.json maps them to (what vue-tsc checks against), and the console's routes answer what a test set.
import { closeWindow } from "./dom.js";

import { createHash } from "node:crypto";
import { existsSync, readFileSync } from "node:fs";
import { registerHooks } from "node:module";
import path from "node:path";
import { after, afterEach } from "node:test";
import { fileURLToPath, pathToFileURL } from "node:url";
import ts from "typescript";
import { compileScript, compileTemplate, parse } from "vue/compiler-sfc";
import { DOMWrapper, enableAutoUnmount, flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import { createI18n } from "vue-i18n";
import { adminForthApi, core, navigations, route, RouterLink, type AdminForthApiRequest } from "./spa.js";
import { alerts, badges } from "./adminforth.js";

const CUSTOM = fileURLToPath(new URL("..", import.meta.url));
const PATHS: Record<string, string[]> = JSON.parse(readFileSync(path.join(CUSTOM, "tsconfig.vue.json"), "utf8"))
  .compilerOptions.paths;

// TypeScript's paths rule: an exact entry, else the pattern with the longest prefix.
function mapped(specifier: string): string | null {
  if (PATHS[specifier]) return PATHS[specifier][0];
  let best = "";
  for (const key of Object.keys(PATHS)) {
    if (key.endsWith("*") && specifier.startsWith(key.slice(0, -1)) && key.length > best.length) best = key;
  }
  return best ? PATHS[best][0].replace("*", specifier.slice(best.length - 1)) : null;
}

const fileSystem = { fileExists: existsSync, readFile: (file: string) => readFileSync(file, "utf8") };

function compileVue(filename: string): string {
  const { descriptor, errors } = parse(readFileSync(filename, "utf8"), { filename });
  if (errors.length) throw errors[0];
  const id = createHash("sha256").update(filename).digest("hex").slice(0, 8);
  const code =
    descriptor.script || descriptor.scriptSetup
      ? compileScript(descriptor, { id, inlineTemplate: true, fs: fileSystem }).content
      : `${compileTemplate({ source: descriptor.template?.content ?? "", filename, id }).code}\nexport default { render };`;
  // Type-only imports go, as the SPA's build drops them (vite.config.ts onlyRemoveTypeImports: false).
  return ts.transpileModule(code, {
    fileName: `${filename}.ts`,
    compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ESNext },
  }).outputText;
}

registerHooks({
  resolve(specifier, context, nextResolve) {
    const target = mapped(specifier);
    return target
      ? { url: pathToFileURL(path.join(CUSTOM, target)).href, shortCircuit: true }
      : nextResolve(specifier, context);
  },
  load(url, context, nextLoad) {
    if (url.endsWith(".css")) return { format: "module", source: "", shortCircuit: true };
    if (!url.endsWith(".vue")) return nextLoad(url, context);
    return { format: "module", source: compileVue(fileURLToPath(url)), shortCircuit: true };
  },
});

enableAutoUnmount(afterEach);
after(closeWindow);

/** A console route's answer: its status (200 by default) and JSON body. */
export type Answer = { status?: number; body?: unknown };
/** What the page sent the console, in order: "POST /withdrawals/…/release" and the JSON body. */
export const sent: { route: string; body: unknown }[] = [];

let answers: Record<string, Answer> = {};
globalThis.fetch = async (input: string | URL | Request, init?: RequestInit) => {
  const url = new URL(String(input), "http://127.0.0.1:3500");
  const routeName = `${init?.method ?? "GET"} ${url.pathname.replace(/^\/admin\/api/, "")}${url.search}`;
  sent.push({ route: routeName, body: typeof init?.body === "string" ? JSON.parse(init.body) : null });
  const answer = answers[routeName];
  if (!answer) return new Response(JSON.stringify({ error: `no answer for ${routeName}` }), { status: 404 });
  return new Response(JSON.stringify(answer.body ?? {}), {
    status: answer.status ?? 200,
    headers: { "Content-Type": "application/json" },
  });
};

export type PageSetup = {
  /** The viewer's permission keys. */
  keys: string[];
  props?: Record<string, unknown>;
  params?: Record<string, string>;
  query?: Record<string, string>;
  /** The route entry's own meta, as index.ts gives it. */
  meta?: Record<string, unknown>;
  /** The console routes' answers, by "METHOD /path" under /admin/api. */
  routes?: Record<string, Answer>;
  /** AdminForth's own API (callAdminForthApi): answers by path, or one function for every call. */
  adminForth?: Record<string, unknown> | ((request: AdminForthApiRequest) => unknown);
};

/** Mounts a custom/ component as the viewer with these keys sees it, once its first reads settled. */
export async function mountPage(file: string, setup: PageSetup) {
  const component = (await import(pathToFileURL(path.join(CUSTOM, file)).href)).default;
  core.adminUser = { pk: "1", username: "viewer@example.invalid", dbUser: {}, permissions: setup.keys };
  Object.assign(route, { params: setup.params ?? {}, query: setup.query ?? {}, meta: setup.meta ?? {} });
  answers = setup.routes ?? {};
  sent.length = 0;
  alerts.length = 0;
  badges.refreshed = 0;
  navigations.length = 0;
  adminForthApi.calls.length = 0;
  const answer = setup.adminForth ?? {};
  adminForthApi.answer = typeof answer === "function" ? answer : (request) => answer[request.path];
  const wrapper = mount(component, {
    props: setup.props,
    attachTo: document.body,
    global: {
      components: { RouterLink },
      plugins: [createI18n({ legacy: false, locale: "en", messages: { en: {} } })],
    },
  });
  await settle();
  return wrapper;
}

/** Lets every pending read and render finish. */
export const settle = async () => {
  for (let round = 0; round < 3; round += 1) await flushPromises();
};

type Found = VueWrapper<any> | DOMWrapper<Element>;

/** The button with this accessible name (or whose name matches), or undefined. */
export function button(wrapper: Found, name: string | RegExp) {
  return wrapper.findAll("button").find((found) => {
    const accessible = (found.attributes("aria-label") ?? found.text()).trim();
    return typeof name === "string" ? accessible === name : name.test(accessible);
  });
}

/** Whether that button is drawn. Assert on this, not on a wrapper: a failing assert serializes what it holds, the whole DOM. */
export const drawn = (wrapper: Found, name: string | RegExp) => button(wrapper, name) !== undefined;

/** The open dialog, wherever it was teleported: the console's own (a native dialog) or AdminForth's. */
export const openDialog = () => new DOMWrapper(document.body).find('dialog[open], [role="dialog"]');

/** Opens a door, picks a choice if given, types the reason (the dialog's last text field) and presses its confirm button. */
export async function decide(
  page: Found,
  door: string | RegExp,
  reason: string,
  options: { confirm?: string; choose?: string } = {},
) {
  await button(page, door)!.trigger("click");
  await settle();
  if (options.choose) await button(openDialog(), options.choose)!.trigger("click");
  await openDialog().findAll('input[type="text"]').at(-1)!.setValue(reason);
  const confirm = options.confirm ?? String(door);
  const pressed = button(openDialog(), confirm)!;
  await (pressed.attributes("type") === "submit"
    ? openDialog().find("form").trigger("submit")
    : pressed.trigger("click"));
  await settle();
}

/** The refusal the open dialog shows. */
export const refusalShown = () => openDialog().find('[role="alert"]').text();

/** The writes the page sent: route and body. */
export const posted = () => sent.filter((request) => request.route.startsWith("POST "));

/** A ResizeObserver that reports this width once it observes: a chart's plot as a browser lays it out. */
export const narrowPlot = (width: number) =>
  class {
    constructor(private readonly report: (entries: { contentRect: { width: number } }[]) => void) {}
    observe() {
      this.report([{ contentRect: { width } }]);
    }
    unobserve() {}
    disconnect() {}
  } as unknown as typeof ResizeObserver;
