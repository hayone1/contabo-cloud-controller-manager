# contabo-cluster-autoscaler Helm chart

This chart installs the [Kubernetes Cluster Autoscaler](https://github.com/kubernetes/autoscaler/tree/master/cluster-autoscaler) with a provider for Contabo. The autoscaler adds worker nodes to a cluster when pods do not fit, and removes the nodes when nobody needs them. The cluster must run Talos Linux.

Contabo bills servers by the month. So the autoscaler keeps a pool of servers that are already paid for, and uses a free server of the pool first. The autoscaler buys a new server only when you turn on orders.

> **The autoscaler erases servers, and the autoscaler cancels servers.** The autoscaler only touches servers with the Contabo tag `cas-pool`. Never give this tag to a server with data that you need.

## Install

The autoscaler needs a private network, its own Contabo firewall and a Talos worker configuration. The [installation guide](https://github.com/hayone1/contabo-cloud-controller-manager/blob/main/docs/autoscaler.md) explains every step. After you prepare these things and write `values.yaml`, install the chart:

```sh
helm install cas oci://ghcr.io/hayone1/charts/contabo-cluster-autoscaler \
  --namespace contabo-autoscaler --values values.yaml
```

Keep `config.dryRun: true` for the first start. With this setting, the autoscaler shows its plan and changes nothing at Contabo.

## Important values

| Value | Default | What the value does |
|---|---|---|
| `config.dryRun` | `false` | With `true`, the autoscaler only shows its plan. |
| `config.nodeGroups` | None | The Contabo products that the autoscaler may use, with the smallest and the largest number of nodes. |
| `config.pool.maxServers` | `0` | The largest number of servers in the pool. The autoscaler does not buy a server above this number. |
| `config.orders.enabled` | `false` | With `true`, the autoscaler may buy servers. Each server costs money. |
| `config.cancelPolicy` | `immediate` | The time when the autoscaler cancels a released server: `immediate`, `beforeRenewal` or `never`. |
| `clusterAutoscaler.image.tag` | `v1.36.2` | The version of the Cluster Autoscaler. Use the same minor version as your cluster. |

## Limits

The live tests used Cloud VPS servers. Nobody has tested the autoscaler with dedicated servers (VDS).
