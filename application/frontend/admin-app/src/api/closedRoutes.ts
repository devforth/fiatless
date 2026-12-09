import type { Express } from "express";

// AdminForth serves its API description and a CDN-scripted docs page with no session check,
// and /aggregate skips the list hooks, so it would bypass the network-mode fence. The console uses none.
export function closeApiDocs(app: Express, base: string): void {
  app.use([`${base}/api-docs`, `${base}/api/v1/openapi.json`, `${base}/adminapi/v1/aggregate`], (_req, res) => {
    res.status(404).end();
  });
}
