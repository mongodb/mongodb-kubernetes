---
kind: fix
date: 2026-12-01
---

* **MongoDB**, **MongoDBMultiCluster**, **MongoDBOpsManager**: `externalAccess.externalDomain` can no longer be set to an empty string. **This is a breaking change** for resources that set it to an empty string. Before, an empty value left multi-cluster deployments with hostnames that do not resolve. If a resource already has an empty `externalDomain`, remove the field. On **MongoDBMultiCluster** and **MongoDBOpsManager**, if other member clusters set a domain, give that member cluster its own domain instead. If a multi-cluster deployment still does not become healthy after that, recreate the resource.
