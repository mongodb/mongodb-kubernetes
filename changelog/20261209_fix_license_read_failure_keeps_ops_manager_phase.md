---
kind: fix
date: 2026-12-09
---

* **MongoDBOpsManager**: Fixed an issue where the resource was marked as `Failed` when the operator could not read the license state from Ops Manager, for example during an Application Database restart. The operator now keeps the current phase of the resource, sets the `LicenseActive` condition to `Unknown`, and retries the read. A license install or release that Ops Manager cannot handle at that moment now sets the resource to `Pending` instead of `Failed`.
