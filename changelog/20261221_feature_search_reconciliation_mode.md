---
kind: feature
date: 2026-12-21
---

* **Search reconciliation mode**: Added `spec.search.mode` to `OperatorConfig`. The default, `Enabled`, preserves single-cluster and hub-and-spoke `MongoDBSearch` deployments when the operator's own cluster is registered. Set `LocalOnly` on each operator to reconcile only its named cluster entry in an operator-per-cluster deployment.
