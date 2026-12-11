---
kind: fix
date: 2026-12-11
---

* **MongoDBSearch**: Fixed an issue where the mongot, Envoy load balancer and metrics forwarder Pods did not use the image pull secret configured with the `registry.imagePullSecrets` Helm value, so they could fail with `ImagePullBackOff` when images are mirrored to an authenticated registry. The secret is now added to these Pods together with any `imagePullSecrets` set in the resource's `statefulSet` or `deployment` overrides.
