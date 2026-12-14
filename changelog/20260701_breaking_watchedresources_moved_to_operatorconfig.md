---
kind: breaking
date: 2026-07-01
---

* **Operator**: The `operator.watchedResources` Helm value and the `-watch-resource` operator flag have been removed, with no replacement in the `OperatorConfig` CR. The operator now always reconciles all MCK custom resources (`mongodb`, `opsmanagers`, `mongodbusers`, `mongodbcommunity`, `mongodbsearch`, `mongodbmulticluster`, `clustermongodbroles`, `voyageais`, `voyagerouters`), so all MCK CRDs must be installed; installing only a subset of the CRDs is no longer supported and the operator fails to start if any of them is missing. The previously implicit enablement of `mongodbmulticluster` (derived from the `multiCluster.clusters` Helm value) is gone: `MongoDBMultiCluster` resources are always reconciled. `ClusterMongoDBRole` support is no longer switched by the watched resources list but is enabled purely by RBAC presence (see the `ClusterMongoDBRole` opt-in entry). Users who previously restricted the watched resources must remove the restriction (the `operator.watchedResources` Helm value or the `-watch-resource` flag) and install the full set of MCK CRDs before upgrading to MCK 2.0.
