
import express from 'express';
import AdminForth from "adminforth";

const FIATLESS_BASE_URL = process.env.FIATLESS_BASE_URL || 'http://localhost:8080';

export function initInternalApi(app: express.Application, admin: AdminForth) {
  app.post(
    '/api/blockchains',
    async (req, res) => {
      const response = await fetch(`${FIATLESS_BASE_URL}/api/v1/blockchains`, {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
        },
        body: JSON.stringify(req.body),
      });
      const data = await response.json();
      res.json(data);
    }
  );
  app.get(
    '/api/blockchains',
    async (req, res) => {
      const response = await fetch(`${FIATLESS_BASE_URL}/api/v1/blockchains`, {
        method: 'GET',
        headers: {
          'Content-Type': 'application/json',
        },
      });
      const data = await response.json();
      res.json(data);
    }
  );
  app.get(
    '/api/blockchains/evm/available',
    async (req, res) => {
      const response = await fetch(`${FIATLESS_BASE_URL}/api/v1/blockchains/evm/available`, {
        method: 'GET',
        headers: {
          'Content-Type': 'application/json',
        },
      });
      const data = await response.json();
      res.json(data);
    }
  );
}
