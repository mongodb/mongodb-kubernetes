---
title: Route VoyageRouter requests by the X-Voyage-Model header when present
kind: feature
date: 2026-12-07
---

* The VoyageRouter now routes requests by the `x-voyage-model` request header when it is present and non-empty, falling back to the model parsed from the JSON request body as before. The Voyage SDKs (0.6.1+) send this header on every inference request, so gateways and clients that route or record usage by header no longer depend on the request body, and requests with no body model (or a non-JSON body) can be routed by header alone. Fallback status codes and messages are unchanged.
