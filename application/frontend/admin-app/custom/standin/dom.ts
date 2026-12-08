// happy-dom's window as the global object, before Vue loads: what @happy-dom/global-registrator's register() does.
import { GlobalWindow, PropertySymbol } from "happy-dom";

const window = new GlobalWindow({ url: "http://127.0.0.1:3500/admin/", console: globalThis.console });
const descriptors = Object.getOwnPropertyDescriptors(window);
for (const key of Object.keys(descriptors)) {
  if (["constructor", "undefined", "NaN", "global", "globalThis"].includes(key)) continue;
  const descriptor = descriptors[key];
  const current = Object.getOwnPropertyDescriptor(globalThis, key);
  if (current?.value !== undefined && current.value === descriptor.value) continue;
  if (descriptor.value === window) descriptor.value = globalThis;
  Object.defineProperty(globalThis, key, { ...descriptor, configurable: true });
}
for (const key of Object.getOwnPropertySymbols(window)) {
  const descriptor = Object.getOwnPropertyDescriptor(window, key)!;
  if (descriptor.value === window) descriptor.value = globalThis;
  Object.defineProperty(globalThis, key, { ...descriptor, configurable: true });
}
(globalThis.document as unknown as Record<symbol, unknown>)[PropertySymbol.defaultView] = globalThis;

/** Closes the window's timers and sockets so the test process can end. */
export const closeWindow = () => window.happyDOM.close();
