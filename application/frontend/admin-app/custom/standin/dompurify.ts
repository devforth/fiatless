// Stand-in for dompurify, which only the SPA installs (see spa.ts): every profile it was given, in order.
export const configured: Record<string, unknown>[] = [];

export default {
  setConfig(config: Record<string, unknown>): void {
    configured.push(config);
  },
  sanitize: (dirty: string): string => dirty,
};
