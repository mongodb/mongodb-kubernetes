---
kind: fix
date: 2026-11-24
---

* **Search Envoy retries**: Fixed an issue where the `MongoDBSearch` managed Envoy load balancer allowed only 3 concurrent retries per mongot cluster, so under load some requests failed without being retried. Retries are now limited by a retry budget: 20% of active plus pending requests, with a floor of `retryBudget.minRetryConcurrency`, which defaults to `maxRequests` / 4 (rounded down, at least 1). With the default limits, this allows 256 to 409 concurrent retries per mongot cluster. Set the budget and the connection and request limits with `spec.clusters[].loadBalancer.managed.circuitBreaker`.
