import type { Express } from "express";

// AdminForth serves its API description and a CDN-scripted docs page with no session check.
export function closeApiDocs(app: Express, base: string): void {
  app.use([`${base}/api-docs`, `${base}/api/v1/openapi.json`], (_req, res) => {
    res.status(404).end();
  });
}
