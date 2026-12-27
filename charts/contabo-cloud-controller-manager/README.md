# contabo-cloud-controller-manager Helm chart

This chart installs the [Contabo cloud controller manager](https://github.com/hayone1/contabo-cloud-controller-manager#readme). The controller connects a Kubernetes cluster to the Contabo API. The controller gives each node the data of its Contabo instance, and the controller makes a Contabo load balancer for a Service of type `LoadBalancer`.

> **The load balancer feature is not stable.** The Contabo load balancer is part of Contabo Labs. Contabo can change the load balancer or its API at any time, and Contabo gives no service level agreement (SLA). Do not use the load balancer for traffic that must not stop.

## Install

1. Create a Secret with the credentials of the Contabo API:

   ```sh
   kubectl -n kube-system create secret generic contabo-api \
     --from-literal=client-id='INT-12345678' \
     --from-literal=client-secret='...' \
     --from-literal=api-user='ops@example.com' \
     --from-literal=api-password='...'
   ```

2. Install the chart:

   ```sh
   helm install contabo-ccm oci://ghcr.io/hayone1/charts/contabo-cloud-controller-manager \
     --namespace kube-system \
     --set credentials.existingSecret=contabo-api \
     --set clusterName=prod
   ```

## Important values

| Value | Default | What the value does |
|---|---|---|
| `clusterName` | `kubernetes` | The name of the cluster. The name becomes part of the name of each load balancer. |
| `controllers` | `["*"]` | The controllers to run. Use `["contabo-load-balancer"]` when another cloud controller manager already handles the nodes. |
| `credentials.existingSecret` | Empty | The name of the Secret with the credentials of the Contabo API. |
| `loadBalancer.acceptLabsConditions` | `false` | With `true`, you accept the conditions of Contabo Labs, and the controller may create load balancers. A new load balancer can cost money. |
| `hostNetwork` | `false` | With `true`, the controller uses the network of the node. |

The file [values.yaml](https://github.com/hayone1/contabo-cloud-controller-manager/blob/main/charts/contabo-cloud-controller-manager/values.yaml) explains every value.
