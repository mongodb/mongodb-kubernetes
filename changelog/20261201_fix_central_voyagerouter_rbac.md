---
kind: fix
date: 2026-12-01
---

* **Central VoyageRouter RBAC**: Fixed the central operator role created by `kubectl mongodb multicluster setup` to grant access to `VoyageRouter` resources. The Operator can now list and watch `voyagerouters` in the `ai.mongodb.com` API group instead of failing with a forbidden error.
