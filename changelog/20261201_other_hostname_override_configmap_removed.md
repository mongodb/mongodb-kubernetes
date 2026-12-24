---
kind: other
date: 2026-12-01
---

* **MongoDB and MongoDBMultiCluster**: The operator no longer creates the `<resource-name>-hostname-override` ConfigMap. The operator deletes existing ones after all database pods have restarted on this version.
