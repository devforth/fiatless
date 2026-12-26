---
title: "Database map"
---

# Database map

Where the schema writes down its rules, and how to read them.

The schema is the v1 baseline migration and the migrations after it, which hold the tables, plus one definition file
for each function and view, which holds the triggers that run the function. Each definition file opens with three
fields: the rule it holds, the mechanism that holds it and what breaks without it. They stand only in the files, under
`application/backend/migrations/definitions` in the repository, beside a page on their conventions. On a running
install, `\d` with a table's name in `psql` lists its triggers and the function each runs.

A generated map of every table, function, trigger and view is not in this release
([Known debts and roadmap](../architecture/known-debts.md)).
