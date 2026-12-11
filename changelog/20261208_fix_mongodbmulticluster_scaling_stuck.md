---
kind: fix
date: 2026-12-08
---

* **MongoDBMultiCluster**: Fixed an issue where scaling a replica set could get stuck in some cases, such as after reordering `clusterSpecList` or removing a cluster from it.
