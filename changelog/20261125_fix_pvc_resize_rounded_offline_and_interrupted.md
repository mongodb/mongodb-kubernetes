---
kind: fix
date: 2026-11-25
---

* **MongoDB, MongoDBMultiCluster and MongoDBOpsManager**: Fixed PersistentVolumeClaim resizes that never finished when the storage provider rounded the new capacity up or expanded the file system only after a pod restart, and resizes interrupted by an operator restart that never restarted the pods. A resize started before the pods restarted after a previous file system expansion no longer finishes before its volumes grow, and one interrupted by an operator restart is detected from any of its pods and grows the volumes to the latest requested size before the pods restart. A resize no longer fails intermittently with an update conflict while the volumes grow. A failed resize now names the PersistentVolumeClaim and the `allowVolumeExpansion` and `operator.enablePVCResize` prerequisites.
