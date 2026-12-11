---
kind: other
date: 2026-12-01
---

* **MongoDB and MongoDBMultiCluster**: The operator no longer creates the `<resource-name>-hostname-override` ConfigMap. Existing ConfigMaps are not deleted and are no longer used once the database pods restart on this version, so you can remove them after the upgrade.
