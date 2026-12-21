---
kind: other
date: 2026-12-04
---

* **ClusterMongoDBRole**: The operator only reads `ClusterMongoDBRole` resources, so its `ClusterRole` for `clustermongodbroles` is tightened from all verbs to `get`, `list` and `watch`. No action is needed; if you manage the operator RBAC manually, you can reduce the permissions in the same way.
