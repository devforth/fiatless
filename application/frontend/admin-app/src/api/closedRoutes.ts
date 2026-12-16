import type { Express } from "express";

// AdminForth tools the console serves to nobody: /aggregate runs the list hooks but is surface nothing needs.
export const CLOSED_TOOLS: readonly string[] = ["aggregate"];

// AdminForth serves its API description and a CDN-scripted docs page to any signed-in role. The console uses none.
export function closeApiDocs(app: Express, base: string): void {
  const tools = CLOSED_TOOLS.map((tool) => `${base}/adminapi/v1/${tool}`);
  app.use([`${base}/api-docs`, `${base}/api/v1/openapi.json`, ...tools], (_req, res) => {
    res.status(404).end();
  });
}
