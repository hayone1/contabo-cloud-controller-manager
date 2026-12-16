# Changelog

## v0.1.0 (not released yet)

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
