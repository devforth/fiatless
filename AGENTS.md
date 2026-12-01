# Agent guide

Fiatless is a self-hosted crypto payment gateway (EVM chains, Tron, Bitcoin, XRPL, Solana): a Go backend in
`application/backend`, an AdminForth console in `application/frontend/admin-app` and a docs site in
`application/frontend/docs-site`.

`CONTRIBUTING.md` holds the rules: how to run the tests, the family dispatch points in shared money code, and the
release gate. Search the code with `rg`; confirm every caller with a text search before you change or delete a symbol.
