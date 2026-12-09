---
title: "Database map"
---

# Database map

Where the schema writes down its rules, and how to read them on a running install.

The schema is the v1 baseline migration and the migrations after it, which hold the tables, plus one definition file
for each function and view, which holds the triggers that run the function. Each definition opens with three lines,
the rule it holds, the mechanism that holds it and what breaks without it, and its catalog comment carries the same
text, so on a running install `\df+` in `psql` shows a function's rule and `\d+` a table's triggers. The definitions
are under `application/backend/migrations/definitions` in the repository, beside a page on their conventions.

A generated map of every table, function, trigger and view is not in this release
([Known debts and roadmap](../architecture/known-debts.md)).
