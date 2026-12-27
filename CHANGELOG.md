# Changelog

## v0.2.1 (not released yet)

This release only changes the Helm charts and the documentation. The programs in the image work as before.

- Both charts have a values schema. Helm now stops with an error when a setting has a wrong type, or when a setting inside a group such as `config` has a wrong name. Earlier, some of these mistakes had no visible effect.
- Both charts have a README, so Artifact Hub can show the installation steps.
- The page [Releases and Artifact Hub](docs/releasing.md) explains how to check the signature of a release.

## v0.2.0 (2026-12-25)

This release adds a cluster autoscaler for Talos clusters. The cloud controller manager only gets newer libraries.

### Features

- The new Helm chart `contabo-cluster-autoscaler` installs the Kubernetes Cluster Autoscaler together with a new program, `contabo-autoscaler-provider`. The image `contabo-cloud-controller-manager` holds both programs of this project. The page [Cluster autoscaler for Contabo](docs/autoscaler.md) explains the installation.
- The autoscaler reuses free servers of a shared pool. Contabo tags show the state of each server, and several clusters in one account can share the pool. A claim token keeps 2 clusters from using the same server.
- When a cluster releases a server, the autoscaler erases the disk, cancels the server and marks the server as free. When a cluster needs the server again, the autoscaler takes back the cancellation.
- The autoscaler can buy servers. Orders are off by default. The settings `pool.maxServers` and `orders.maxPerDay` limit the orders.
- With `dryRun: true`, the autoscaler only shows its plan.
- All live tests used Cloud VPS servers. Nobody has tested the autoscaler with dedicated servers (VDS).

## v0.1.0 (2026-12-16)

This release is the first release of the Contabo cloud controller manager.

**The load balancer feature is not stable.** The Contabo load balancer is part of Contabo Labs. Contabo can change the load balancer or its API at any time, and Contabo gives no SLA.

### Features

- The `cloud-node` controller sets the provider ID `contabo://<instance id>`, the addresses, the product, the region and the zone of each node. The controller finds the instance of a node by the provider ID, by an address or by the name.
- The `cloud-node-lifecycle` controller removes a node after its instance is deleted. The controller never removes a node with a provider ID of another provider.
- The `service` controller makes a Contabo load balancer for each Service of type `LoadBalancer` without a load balancer class.
- The `contabo-load-balancer` controller makes a Contabo load balancer for each Service with the class `contabo.com/load-balancer`. This controller can run next to another load balancer implementation.
- Annotations set the protocol, the port, the host names, the redirect, the algorithm, the backend port and the nodes of a load balancer.
- The annotation `load-balancer.contabo.com/id` uses an existing load balancer. The controller never cancels such a load balancer.
- Every update sends the revision of the load balancer. The controller reads the load balancer again when someone else changed the load balancer in the meantime.
- A delete of a Service removes the servers and cancels the load balancer. A new Service with the same name takes back the cancellation.
- The Helm chart installs the controller with leader election, a non-root user and a read-only file system.
