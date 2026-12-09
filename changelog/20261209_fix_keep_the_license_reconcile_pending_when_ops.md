---
kind: fix
date: 2026-12-09
---

* **MongoDBOpsManager**: Fixed an issue where the resource went to the `Failed` phase when Ops Manager was temporarily unavailable during license reconciliation. The resource now stays `Pending` until Ops Manager is available again.
