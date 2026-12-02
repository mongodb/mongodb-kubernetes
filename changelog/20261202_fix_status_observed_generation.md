---
kind: fix
date: 2026-12-02
---

* **Status observed generation**: Fixed an issue where `status.observedGeneration` (for `MongoDBOpsManager`, its `applicationDatabase`, `opsManager` and `backup` status sections) could report a spec change as observed before the Operator had reconciled it, when the spec was updated while a reconciliation was in progress.
