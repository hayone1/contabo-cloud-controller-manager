# Contabo cloud controller manager

[![CI](https://github.com/hayone1/contabo-cloud-controller-manager/actions/workflows/ci.yml/badge.svg)](https://github.com/hayone1/contabo-cloud-controller-manager/actions/workflows/ci.yml)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/hayone1/contabo-cloud-controller-manager/badge)](https://scorecard.dev/viewer/?uri=github.com/hayone1/contabo-cloud-controller-manager)
[![Artifact Hub: controller](https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/contabo-cloud-controller-manager)](https://artifacthub.io/packages/search?repo=contabo-cloud-controller-manager)
[![Artifact Hub: autoscaler](https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/contabo-cluster-autoscaler)](https://artifacthub.io/packages/search?repo=contabo-cluster-autoscaler)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)

The Contabo cloud controller manager connects a Kubernetes cluster to the Contabo API. The controller gives each node the data of its Contabo instance: the provider ID, the addresses, the product and the location. The controller also makes a Contabo load balancer for a Service of type `LoadBalancer`.

> [!WARNING]
> **The load balancer feature is not stable.** The Contabo load balancer is part of Contabo Labs. Contabo Labs products are tests. Contabo can change the load balancer or its API at any time, and Contabo gives no service level agreement (SLA) for the load balancer. The public API documentation of Contabo does not describe the load balancer yet. This project uses the API calls that the Customer Control Panel of Contabo uses. Do not use the load balancer for traffic that must not stop.

## What the controller does

The controller has 4 parts. Each part is a controller that you can turn on or off with the `--controllers` flag.

| Controller | What the controller does |
|---|---|
| `cloud-node` | The controller sets the provider ID `contabo://<instance id>`, the addresses, the region and the zone of a new node. The zone comes from the name of the data center, for example `european-union-2`. |
| `cloud-node-lifecycle` | The controller removes a node from the cluster after the Contabo instance of the node is deleted. The controller marks a node as shut down when the instance is stopped. |
| `service` | The controller makes a load balancer for each Service of type `LoadBalancer` without `spec.loadBalancerClass`. This controller is the standard service controller of Kubernetes. |
| `contabo-load-balancer` | The controller makes a load balancer for each Service of type `LoadBalancer` with `spec.loadBalancerClass: contabo.com/load-balancer`. |

The `contabo-load-balancer` controller is useful when another component already handles Services without a class. For example, the node IPAM of Cilium gives node addresses to Services without a class. With the class, the Contabo controller and Cilium do not fight over the same Service.

## Install

You need a Contabo API user. The Contabo API user needs the client ID, the client secret, the user name and the password. You find the client ID and the client secret in the Customer Control Panel under **API**.

1. Create a Secret with the credentials in the `kube-system` namespace:

   ```sh
   kubectl -n kube-system create secret generic contabo-api \
     --from-literal=client-id='INT-12345678' \
     --from-literal=client-secret='...' \
     --from-literal=api-user='ops@example.com' \
     --from-literal=api-password='...'
   ```

2. Install the Helm chart:

   ```sh
   helm install contabo-ccm oci://ghcr.io/hayone1/charts/contabo-cloud-controller-manager \
     --namespace kube-system \
     --set credentials.existingSecret=contabo-api \
     --set clusterName=prod
   ```

3. Check that the controller runs:

   ```sh
   kubectl -n kube-system logs deploy/contabo-ccm-contabo-cloud-controller-manager
   ```

   The log shows `Starting the contabo-load-balancer controller` when the controller is ready.

### Use only the load balancer controller

Some clusters already have a cloud controller manager for the nodes. For example, Talos Linux has its own cloud controller manager. In such a cluster, run only the `contabo-load-balancer` controller. Then the Contabo controller does not change the nodes, and the Contabo controller does not touch Services without a class.

```sh
helm install contabo-ccm oci://ghcr.io/hayone1/charts/contabo-cloud-controller-manager \
  --namespace kube-system \
  --set credentials.existingSecret=contabo-api \
  --set 'controllers={contabo-load-balancer}'
```

### Let the controller create load balancers

By default, the controller does not create a load balancer. To create a load balancer, Contabo asks you to accept 2 conditions: the no-SLA notice of Contabo Labs and the general terms of Contabo. The Customer Control Panel asks for the same conditions. Set `loadBalancer.acceptLabsConditions=true` to accept the conditions for the controller.

Without this value, the controller can still use a load balancer that already exists. Put the id of the load balancer into the annotation `load-balancer.contabo.com/id`. See [Use an existing load balancer](#use-an-existing-load-balancer).

## Use a load balancer

A Contabo load balancer listens on 1 port and sends the traffic to up to 10 servers. A server is the main IPv4 address of a Contabo instance and a port. Thus a Service gets a load balancer for 1 port only.

The example below makes a load balancer for an ingress controller. The load balancer passes the TLS traffic on port 443 to the node port of the Service on each node.

```yaml
apiVersion: v1
kind: Service
metadata:
  name: ingress
  namespace: ingress
  annotations:
    load-balancer.contabo.com/protocol: TLS
spec:
  type: LoadBalancer
  loadBalancerClass: contabo.com/load-balancer
  selector:
    app: ingress
  ports:
    - name: https
      port: 443
      targetPort: 8443
```

After about 1 minute, the Service shows the address of the load balancer:

```sh
kubectl -n ingress get service ingress
```

The status of the Service uses `ipMode: Proxy`. The load balancer ends each connection and opens a new connection to a server. Thus the traffic from inside the cluster to the address of the load balancer also goes through the load balancer.

### Annotations

| Annotation | Values | Default | What the annotation does |
|---|---|---|---|
| `load-balancer.contabo.com/protocol` | `TCP`, `TLS`, `HTTP`, `HTTPS` | `TCP` | The protocol of the load balancer. See [Protocols](#protocols). |
| `load-balancer.contabo.com/service-port` | A port name or a port number | The only port | The port of the Service for the load balancer. A Service with more than 1 port needs this annotation. |
| `load-balancer.contabo.com/hostnames` | Host names, separated by commas | None | The host names of the load balancer, for example `shop.example.com,www.example.com`. `HTTPS` needs at least 1 host name. `TLS` accepts host names. The load balancer accepts 16 host names at most and no wildcard. |
| `load-balancer.contabo.com/redirect-http-to-https` | `true`, `false` | `false` | With `true`, the load balancer sends a redirect from HTTP to HTTPS. Only `HTTPS` accepts this annotation. |
| `load-balancer.contabo.com/algorithm` | `round_robin`, `least_conn` | `round_robin` | The way that the load balancer selects a server. |
| `load-balancer.contabo.com/backend-port` | `node-port`, `target-port` or a port number | `node-port` | The port on the servers. See [Backend ports](#backend-ports). |
| `load-balancer.contabo.com/node-selector` | A label selector | All nodes | Only the nodes that match the selector become servers, for example `node-role.kubernetes.io/ingress=true`. |
| `load-balancer.contabo.com/name` | 1 to 64 letters, digits, spaces, `_` or `-` | `k8s-<cluster>-<namespace>-<service>` | The name of the load balancer. The controller finds the load balancer of a Service by this name. |
| `load-balancer.contabo.com/id` | The id of a load balancer | None | The controller uses this existing load balancer. See [Use an existing load balancer](#use-an-existing-load-balancer). |
| `load-balancer.contabo.com/cancel-on-delete` | `true`, `false` | `true` | With `false`, the controller does not cancel the load balancer when you delete the Service. See [Delete a load balancer](#delete-a-load-balancer). |

### Protocols

- `TCP` passes the TCP connections to the servers. The servers do not see the address of the client.
- `TLS` passes the TLS connections to the servers without decryption. The servers keep their own certificates. With host names, the load balancer accepts only connections for these host names. The servers do not see the address of the client.
- `HTTP` sends HTTP requests to the servers. The load balancer adds the address of the client in the `X-Forwarded-For` header.
- `HTTPS` gets a Let's Encrypt certificate for the host names and ends the TLS connection. The load balancer sends plain HTTP to the servers and adds the `X-Forwarded-For` header. The certificate comes only after the DNS records of the host names point to the load balancer. Until then, the status of the load balancer is `waiting_for_dns`.

### Backend ports

- `node-port` sends the traffic to the node port of the Service on each selected node. With `externalTrafficPolicy: Local`, the controller selects only the nodes that have a ready pod of the Service.
- `target-port` sends the traffic to the target port of the Service, but only on the nodes that have a ready pod of the Service. Use `target-port` for pods in the host network, for example an ingress controller with `hostNetwork: true`.
- A port number sends the traffic to that port on each selected node.

The connections to the servers do not come from the address of the load balancer. The connections come from other Contabo addresses, for example `84.39.150.2`. If a firewall protects the nodes, the firewall must accept these addresses on the backend port.

### Use an existing load balancer

During the Labs phase, an account can have only 1 load balancer in each location. Thus you often need to use a load balancer that already exists, for example a load balancer that Terraform made. Put the id of the load balancer into the annotation `load-balancer.contabo.com/id`:

```yaml
metadata:
  annotations:
    load-balancer.contabo.com/id: 5ef3a4f7-a361-4b66-88cf-893846193ed5
    load-balancer.contabo.com/name: codejourney
```

Also set `load-balancer.contabo.com/name` to the current name of the load balancer. Without this annotation, the controller renames the load balancer to the default name.

The controller changes the settings of the existing load balancer to the settings of the Service. The controller never cancels a load balancer that the Service names with the `id` annotation. When you delete the Service, the controller only removes the servers of the load balancer.

### Delete a load balancer

The Contabo API has no call that deletes a load balancer at once. When you delete a Service, the controller first removes the servers of the load balancer. Then the controller cancels the load balancer.

Contabo keeps a cancelled load balancer until the end of the contract period, which is about 1 month. Until that date, the cancelled load balancer still counts against the limit of 1 load balancer. Thus you cannot create a new load balancer in the same location during that time. If you create the Service again before that date, the controller takes back the cancellation and uses the same load balancer again.

Set `load-balancer.contabo.com/cancel-on-delete: "false"` to keep the load balancer when you delete the Service.

## Limits

- **The feature is not stable.** Contabo can change the load balancer API at any time. A change can stop the controller until a new version of the controller is released.
- **1 load balancer for each location.** During the Labs phase, Contabo allows only 1 load balancer in each location. The only location is `EU`. A cancelled load balancer also counts until its cancel date.
- **1 port for each load balancer.** A load balancer listens on 1 port. A Service with more ports needs the `service-port` annotation, and the other ports get no load balancer.
- **10 servers at most.** If more than 10 nodes match, the controller uses the first 10 nodes by name. Use the `node-selector` annotation to select the nodes.
- **No active health checks.** The load balancer sends traffic to a server that does not answer, until the connections fail. In a test, a server without a listening port made about 17% of the requests fail for more than 6 minutes. Make sure that each server has a listening port, or use `target-port` so that the controller selects only nodes with ready pods.
- **No UDP, no IPv6, no sticky sessions, no PROXY protocol.** The Contabo load balancer does not support these features yet.
- **Every change makes the load balancer pending for about 10 seconds.** In tests, the traffic did not stop during a change. The controller sends a change only when a setting is different.

## Configuration

The controller reads its configuration from environment variables. The Helm chart sets the variables from its values.

| Variable | Default | What the variable does |
|---|---|---|
| `CONTABO_CLIENT_ID` | None | The client ID of the Contabo API. |
| `CONTABO_CLIENT_SECRET` | None | The client secret of the Contabo API. |
| `CONTABO_API_USER` | None | The user name of the Contabo API user. |
| `CONTABO_API_PASSWORD` | None | The password of the Contabo API user. |
| `CONTABO_ACCEPT_LABS_CONDITIONS` | `false` | With `true`, the controller accepts the conditions of Contabo Labs when the controller creates a load balancer. |
| `CONTABO_LOAD_BALANCER_REGION` | `EU` | The location of new load balancers. |
| `CONTABO_API_URL` | `https://api.contabo.com` | The address of the Contabo API. |
| `CONTABO_AUTH_URL` | The Contabo token endpoint | The address that gives the access tokens. |

The controller also accepts the flags of every Kubernetes cloud controller manager, for example `--cluster-name`, `--controllers` and `--leader-elect`. Run the image with `--help` to see the flags.

## Development

You need Go and, for the chart, Helm.

```sh
make test        # run the unit tests
make lint        # run gofmt, go vet and golangci-lint
make chart-lint  # check the Helm charts
make build       # build the binaries into ./bin
```

The unit tests use a fake Contabo API. The tests need no Contabo account.

The page [Releases and Artifact Hub](docs/releasing.md) explains how to make and check a release.

## Cluster autoscaler

This repository also holds the Contabo provider of the [Kubernetes Cluster Autoscaler](https://github.com/kubernetes/autoscaler/tree/master/cluster-autoscaler). The autoscaler adds and removes worker nodes of a Talos cluster. The autoscaler uses servers again that are already paid for, and buys a new server only when you allow orders. The Helm chart `contabo-cluster-autoscaler` installs the autoscaler. The chart does not need the cloud controller manager. The page [Cluster autoscaler for Contabo](docs/autoscaler.md) explains the installation and every setting.

## License

The project uses the Apache License 2.0. See [LICENSE](LICENSE).
