// Stand-in for dompurify, which only the SPA installs (see spa.ts): every profile and hook it was given, in order.
export const configured: Record<string, unknown>[] = [];
export const hooks: [string, (node: Node) => void][] = [];

export default {
  setConfig(config: Record<string, unknown>): void {
    configured.push(config);
  },
  addHook(entryPoint: string, hook: (node: Node) => void): void {
    hooks.push([entryPoint, hook]);
  },
  sanitize: (dirty: string): string => dirty,
};
