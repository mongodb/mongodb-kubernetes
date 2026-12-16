---
title: Route Voyage requests by the model header
kind: feature
date: 2026-12-07
---

* VoyageRouter routes by the `X-Voyage-Model` request header, which Voyage SDKs 0.6.1 and later send. If the header is absent or empty, VoyageRouter uses the model in the JSON request body.
