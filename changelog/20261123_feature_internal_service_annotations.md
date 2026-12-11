---
kind: feature
date: 2026-11-23
---

* **MongoDB and MongoDBMultiCluster**: Added `spec.internalConnectivity.annotations`. On the `MongoDB` resource it is available at three levels — top-level `spec.internalConnectivity`, per-component (`spec.shard`, `spec.configSrv`, `spec.mongos`), and per-member-cluster `clusterSpecList[]`; on the `MongoDBMultiCluster` resource at two levels — top-level `spec.internalConnectivity` and per-member-cluster `clusterSpecList[]`. The operator merges these annotations onto the internal per-pod Services (`<pod>-svc`) it creates in multi-cluster topologies, with the most specific entry winning on key conflicts, and preserves annotations applied by other tools across reconciles. The per-pod Services support the same placeholder substitution as `spec.externalAccess.externalService.annotations`. On the `MongoDB` resource the field is accepted but has no effect on single-cluster deployments.
