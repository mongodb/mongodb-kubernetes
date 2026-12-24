---
kind: fix
date: 2026-12-10
---

* **MongoDB**, **MongoDBCommunity**: When the automation agent's x509 certificate can't be read, the error now says whether the certificate is missing or present but malformed, names the secret it came from, and lists common formatting problems to check.
* **MongoDBCommunity**: Fixed x509 agent authentication failing when the agent certificate secret's `tls.crt` lists the private key before the certificate.
