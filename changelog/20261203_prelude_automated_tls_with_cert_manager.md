---
kind: prelude
date: 2026-12-03
---

# Automated TLS with cert-manager

MCK can now automatically issue and renew the TLS certificates your deployments use. Set `spec.security.managedCertificate` on a `MongoDB`, `MongoDBMultiCluster` or `MongoDBOpsManager` resource, and the operator uses the cert-manager instance already running in your cluster to create and issue the certificates the deployment needs. It creates the cert-manager `Certificate` objects, keeps them renewed, derives the secrets the pods mount, and publishes the CA trust bundles the members use to validate each other. You no longer have to create certificate secrets and replace them before they expire.

Certificates are split into two independent categories, server and client, each with its own certificate authority. Leave the issuers (under `spec.security.managedCertificate`) unset and the operator sets up its own self-signed CA per category; point `issuerRef` at an issuer you already use to keep signing with your own CA. Applications that authenticate with x509 certificates can request a client certificate using the `MongoDBUser` resource by setting `spec.clientCertificate`. Multi-cluster deployments share one certificate per component whose DNS SANs cover every member cluster, with the CA bundles copied into each of them. Deployments that already run on certificates you manage yourself can be migrated to managed certificates, including to a different CA. Complete details can be found in the [public documentation](https://www.mongodb.com/docs/kubernetes/current/operator-managed-certificates/).

## What's New

**Certificate rotation without an outage:** cert-manager renews the leaf certificates before they expire, and the operator rolls the members that need the new files. When the CA itself changes, the operator makes sure that the trust bundle has both CAs until you prune the previous one, so the members that have not restarted yet still recognize the ones that have.

**Client certificates for applications:** The `MongoDBUser` resource's `spec.clientCertificate` field can be used to request the client certificate that applications use to connect to the database. If this field is set, the operator issues a client x509 certificate and registers the user under its subject.

**Migrating to automated TLS:** Deployments configured with certificates that you create manually can also be migrated to use managed certificates.

**Multi-cluster deployments:** One certificate per component covers every member cluster, and the CA trust bundles are replicated into each of them, so members spread across clusters keep recognizing each other.

## Prerequisites

cert-manager has to be installed in the cluster, and the operator has to be given the cert-manager related RBAC. The appropriate RBAC is configured by setting the Helm field `security.managedCertificate.enabled`. The operator decides once, at startup, whether it may use cert-manager, so installing cert-manager afterwards means restarting the operator.

## Notable Limitation

Support for `MongoDBSearch` custom resources is currently not available, but it is coming soon.
