---
kind: breaking
date: 2026-12-23
---

* **OLM install modes**: Restricted OLM installations to `OwnNamespace`. The MCK 1.x `ClusterServiceVersion` incorrectly advertised support for `SingleNamespace` and `AllNamespaces`, but the bundle did not provision the required workload `ServiceAccount` objects or their permissions outside the operator's namespace. As a result, workloads such as `MongoDBOpsManager` could not start in other namespaces with the default installation.
