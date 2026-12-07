---
kind: fix
date: 2026-12-01
---

* **MongoDBOpsManager**, **MongoDBSearch**: Deletion now runs from a finalizer, so cleanup finishes before the resource is removed and is retried on failure. The resource stays `Terminating` until the operator has removed the Kubernetes resources it owns, including those in member clusters, where owner references cannot garbage collect. For `MongoDBOpsManager`, the license is released before the owned resources are removed. An external AppDB is never touched. To finish a deletion whose cleanup keeps failing, remove the finalizer or set `mongodb.com/disable-reconciliation: "true"`.
