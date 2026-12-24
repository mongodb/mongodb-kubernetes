---
kind: breaking
date: 2026-07-01
---

* **Operator**: The `operator.watchedResources` Helm value and the `-watch-resource` operator flag are no longer used and have no replacement in the `OperatorConfig` CR. The operator now always watches all MCK custom resources, so all MCK CRDs must be installed. `ClusterMongoDBRole` support is no longer switched by the watched resources list but is enabled purely by RBAC presence (see the `ClusterMongoDBRole` opt-in entry).
