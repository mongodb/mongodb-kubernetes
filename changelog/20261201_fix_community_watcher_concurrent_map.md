---
kind: fix
date: 2026-12-01
---

* **MongoDBCommunity**: Fixed an operator crash when two or more `MongoDBCommunity` resources reconcile at the same time. The operator now synchronizes access to the map that records which `Secrets` and `ConfigMaps` it watches for each resource.
