---
kind: feature
date: 2026-11-29
---

* **MongoDBSearch**: The operator now checks the Search TLS certificates and CA bundles it mounts, including the managed load balancer certificates. It reports problems that will prevent Search from working, such as an expired certificate, a certificate not signed by the configured CA, a missing hostname, a wrong key password or a private key that does not match, in `status.warnings`. These checks never change the resource phase.
