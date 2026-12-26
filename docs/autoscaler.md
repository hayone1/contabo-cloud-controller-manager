# Cluster autoscaler for Contabo

The autoscaler adds worker nodes to a Talos cluster on Contabo when pods do not fit on the existing nodes. The autoscaler removes the nodes again when the cluster does not need the nodes any more. This page is for the owner of the Contabo account and of the cluster.

The autoscaler has 2 parts. The first part is the [Kubernetes Cluster Autoscaler](https://github.com/kubernetes/autoscaler/tree/master/cluster-autoscaler), which decides when a node group must grow or shrink. The second part is the Contabo provider of this project, which finds, installs and releases the servers. One Helm chart, `contabo-cluster-autoscaler`, installs both parts in one pod.

> [!WARNING]
> **The autoscaler erases servers, cancels servers and can buy servers.** The autoscaler only does so with servers that have the Contabo tag `cas-pool`, and with servers that the autoscaler buys. Never put the tag `cas-pool` on a server with data that you need. Orders are off until you set `orders.enabled: true`.

## What happens when the cluster grows or shrinks

When a pod does not fit, the autoscaler works through these steps:

1. The autoscaler looks for a free server in the pool. The autoscaler prefers a server without a cancel date.
2. The autoscaler claims the server, so that no other cluster can take the server.
3. If the server has a cancel date, the autoscaler takes back the cancellation. Contabo then bills the server again after the paid month.
4. If the pool has no free server and orders are on, the autoscaler buys a server.
5. The autoscaler puts the server behind the Contabo firewall and into the private network of the cluster.
6. The autoscaler installs Talos on the server. The server then joins the cluster as a new node.

When a node is not needed any more, the autoscaler works through these steps:

1. The autoscaler moves the pods to other nodes.
2. The autoscaler cancels the server. Contabo keeps the server until the end of the paid month.
3. The autoscaler erases the disk of the server and removes the node from the cluster.
4. The autoscaler removes the server from the private network and from the firewall of the cluster.
5. The autoscaler marks the server as free. Until the end of the paid month, every cluster in the same Contabo account can use the server.

## The tags of the pool

The pool is the set of all servers with the tag `cas-pool`. The state of a server is in its Contabo tags, so you can see the state in the Customer Control Panel. Several clusters can share one pool.

| Tag | Meaning |
|---|---|
| `cas-pool` | The autoscaler may erase, use and cancel the server. |
| `cas-free` | No cluster uses the server. |
| `cas-cluster-<cluster>` | The cluster `<cluster>` uses the server, for example `cas-cluster-prod`. |
| `cas-cancelled` | The server has a cancel date. The tag is only a hint for people. The autoscaler always reads the real cancel date from the Contabo API. |
| `cas-quarantine` | The installation failed 3 times. No cluster uses the server until a person removes the tag. |

The autoscaler also changes the display name of a server. The display name `cas-prod-tik9ls-4f9c2a01` is the claim token of the cluster `prod`. Do not change the display name of a server that a cluster uses. If you change the name anyway, the autoscaler writes the claim token again.

To add your own server to the pool, give the server the 2 tags `cas-pool` and `cas-free`. The server needs the private networking add-on. The autoscaler erases the server before the first use.

To take a free server out of the pool, remove the tags `cas-pool` and `cas-free`. Then check the cancel date of the server.

## Before you start

You need these things:

- The cluster runs Talos 1.13 or newer, and the nodes talk to each other over a Contabo private network.
- **A separate Contabo firewall for the autoscaler nodes.** The autoscaler adds and removes servers in this firewall. If Terraform manages the list of servers in a firewall, Terraform would remove the servers of the autoscaler again. So do not use the firewall of the Terraform nodes. The firewall needs 2 rules:
  - The firewall accepts all traffic from the address range of the private network.
  - The firewall accepts TCP port 50000 from the public addresses of the cluster nodes. Do not open port 50000 for everybody. During the installation, Talos accepts a configuration from anyone who can reach this port.
- **The Talos firewall of the existing nodes accepts the whole private network.** A new node gets an address from the private network that nobody knows in advance. If the Talos firewall only accepts the addresses of the existing nodes, the new node cannot join.
- A Talos worker configuration of the cluster. The configuration must not contain settings of one single node, for example a host name, an address or a volume for a disk that the new servers do not have. `kubelet` must select its address from the range of the private network.
- A talosconfig with the role `os:admin`. The autoscaler uses the talosconfig only to erase a server.

## Install the autoscaler with Terraform

If the module [terraform-contabo-kubernetes](https://github.com/hayone1/terraform-contabo-kubernetes) 0.3.0 or newer manages your cluster, set the input `autoscaler` of the module. The module then makes the firewall, the worker configuration and the Secrets, and installs the Helm chart. The section "Add and remove nodes automatically" in the README of the module shows an example. Skip the next section in that case.

## Install the autoscaler

1. Create a namespace for the autoscaler:

   ```sh
   kubectl create namespace contabo-autoscaler
   ```

2. Create a Secret with the credentials of the Contabo API:

   ```sh
   kubectl -n contabo-autoscaler create secret generic contabo-api \
     --from-literal=client-id='INT-12345678' \
     --from-literal=client-secret='...' \
     --from-literal=api-user='ops@example.com' \
     --from-literal=api-password='...'
   ```

3. Create a Secret with the Talos files. The Secret gives full control over the cluster, so do not give other people read access to the namespace.

   ```sh
   kubectl -n contabo-autoscaler create secret generic contabo-autoscaler-talos \
     --from-file=worker.yaml --from-file=talosconfig
   ```

4. Write the file `values.yaml`. Keep `dryRun: true` for the first start.

   ```yaml
   credentials:
     existingSecret: contabo-api
   talos:
     existingSecret: contabo-autoscaler-talos
   config:
     cluster: prod
     dryRun: true
     privateNetworkId: 12345
     firewallId: 993cc315-69f1-4753-a703-d80fdfeb5621
     nodeGroups:
       - name: v154-eu
         productId: V154
         maxSize: 2
         capacity: { cpu: "6", memory: 12Gi, ephemeral-storage: 200Gi }
         reserved: { cpu: 50m, memory: 900Mi, ephemeral-storage: 20Gi }
     pool:
       maxServers: 3
     install:
       talosVersion: v1.14.5
   clusterAutoscaler:
     image:
       tag: v1.36.2
   ```

   Set `clusterAutoscaler.image.tag` to a version with the same minor version as your cluster. For example, a cluster with Kubernetes 1.36 needs a tag that starts with `v1.36`.

5. Install the Helm chart:

   ```sh
   helm install cas oci://ghcr.io/hayone1/charts/contabo-cluster-autoscaler \
     --namespace contabo-autoscaler --values values.yaml
   ```

6. Start more pods than the cluster can hold, and look at the plan of the autoscaler:

   ```sh
   kubectl -n contabo-autoscaler get contabomachines -o wide
   ```

   With `dryRun: true`, the column `MESSAGE` shows what the autoscaler would do, for example `dry run: the provider would claim the server 203873840`. The autoscaler changes nothing at Contabo.

7. Set `dryRun: false` and run `helm upgrade` with the same values.

## Settings

All settings below are under `config` in the values of the Helm chart.

| Setting | Default | What the setting does |
|---|---|---|
| `cluster` | None | The name of the cluster. Every cluster in the same Contabo account needs its own name, because the name is part of the tag. |
| `region` | `EU` | The region of the servers. |
| `privateNetworkId` | None | The id of the private network of the cluster. |
| `firewallId` | None | The id of the Contabo firewall for the autoscaler nodes. |
| `dryRun` | `false` | With `true`, the autoscaler only shows its plan. Nodes that already exist stay, and the autoscaler does not release their servers until `dryRun` is `false` again. |
| `nodeGroups` | None | The list of node groups. See the next table. |
| `pool.maxServers` | `0` | The largest number of servers in the pool, for all clusters together. The autoscaler does not buy a server above this number. Two clusters that order at the same moment can together go 1 server above this number. |
| `pool.minRemainingTime` | `48h` | The autoscaler does not use a cancelled server that is closer to its cancel date than this time. |
| `pool.claimSettleTime` | `15s` | The waiting time after a claim. In this time, another cluster that chose the same server becomes visible. |
| `orders.enabled` | `false` | With `true`, the autoscaler may buy servers. |
| `orders.maxPerDay` | `1` | The largest number of orders in 24 hours. |
| `orders.period` | `1` | The contract period of a new server in months: 1, 12 or 24. |
| `cancelPolicy` | `immediate` | The time of the cancellation. See [Choose when to cancel](#choose-when-to-cancel). |
| `renewalMargin` | `72h` | The time before the next billing date for the policy `beforeRenewal`. |
| `install.talosVersion` | None | The Talos version of new nodes, for example `v1.14.5`. Use the version of the cluster. |
| `install.extensions` | None | The Talos system extensions of new nodes, for example `siderolabs/iscsi-tools`. |
| `install.kernelArgs` | None | More kernel arguments for new nodes. |
| `install.nameservers` | `1.1.1.1`, `8.8.8.8` | The DNS servers during the installation. |
| `install.disk` | `/dev/sda` | The system disk of the server. |
| `install.privateInterface` | `eth1` | The network interface of the private network. |

Each node group has these settings:

| Setting | Default | What the setting does |
|---|---|---|
| `name` | None | The name of the node group. Each node of the group gets the label `autoscaler.contabo.com/node-group` with this name. |
| `productId` | None | The Contabo product, for example `V154`. |
| `minSize`, `maxSize` | `0` | The smallest and the largest number of nodes. |
| `capacity` | None | The size of a node. The autoscaler needs the size before the first node exists. |
| `reserved` | None | The part of the capacity that the system uses. Compare `capacity` and `allocatable` of an existing node to find the values. |
| `labels` | None | The Kubernetes labels of the nodes. |
| `taints` | None | The Kubernetes taints of the nodes. |

If `reserved` is too small, the autoscaler believes that a pod fits on a new node although the pod does not fit. The autoscaler then adds a node, and the pod still waits.

## Let a pod use an autoscaler node

If the node group has a taint, only pods with a matching toleration can start or use an autoscaler node. For example, a node group with the taint `{ key: burst, value: "true", effect: NoSchedule }` needs this toleration in the pod:

```yaml
tolerations:
  - key: burst
    operator: Exists
    effect: NoSchedule
```

The pod also needs CPU and memory requests, because the autoscaler compares the requests with the free space on the nodes. The pod still uses an existing node when the pod fits there. To force the pod onto an autoscaler node, add the node selector `autoscaler.contabo.com/node-group: <name of the node group>`.

## Upgrade the cluster

- **Kubernetes.** `talosctl upgrade-k8s` also upgrades the running autoscaler nodes. After the upgrade, put the new worker configuration into the Secret and restart the autoscaler, so that new nodes start with the new version. Set `clusterAutoscaler.image.tag` to the same minor version as the cluster. The Terraform module does these steps for you, except for the image tag.
- **Talos.** Change `install.talosVersion`. Only new nodes get the new version. To replace a running node, move its pods away and wait until the autoscaler removes the node.
- **`talosctl health` with lists of nodes.** The command fails with `unexpected nodes with IPs` when an autoscaler node is not in the list. Add the private addresses of the autoscaler nodes to `--worker-nodes`.

## Choose when to cancel

Contabo bills a server one month in advance. A cancelled server stays until the end of the paid month. So the 3 policies cost the same in the first month, but the policies differ after that month:

- `immediate` cancels a server right after the cluster released the server. An unused server never costs a second month, also when the autoscaler stops working later. This policy is the default.
- `beforeRenewal` keeps a free server without a cancel date. The autoscaler cancels the server 72 hours before the next billing date (`renewalMargin`). A reuse is simpler, because the autoscaler does not have to take back a cancellation. If the autoscaler does not run at that time, Contabo bills another month.
- `never` does not cancel servers. Contabo bills the servers every month until you cancel the servers.

## Let the autoscaler buy servers

1. Set `pool.maxServers` to the number of servers that you want to pay for at most.
2. Set `orders.maxPerDay` to the number of orders that you accept in 24 hours.
3. Set `orders.enabled` to `true`.

The autoscaler records every order as a Kubernetes Event with the reason `ServerOrdered`, and in the metric `contabo_autoscaler_orders_total`. The autoscaler never sends the same order twice. If Contabo does not answer an order, the autoscaler searches for the new server for 15 minutes before the autoscaler orders again.

## Find out what went wrong

Look at the machines first. The autoscaler keeps one `ContaboMachine` object for each node that the autoscaler wants:

```sh
kubectl -n contabo-autoscaler get contabomachines -o wide
kubectl -n contabo-autoscaler get events
kubectl -n contabo-autoscaler logs deployment/cas-contabo-cluster-autoscaler -c provider
```

| Phase or error | What the phase or the error means |
|---|---|
| `Claiming` | The autoscaler wrote its claim token and waits 15 seconds. |
| `Preparing` | The autoscaler changes the network and the firewall, or waits for a new server. |
| `Installing` | The server starts Talos. |
| `Joining` | Talos has its configuration, and the node is not ready yet. |
| `Ready` | The node works. |
| `NoFreeServer` | The pool has no free server, and the limits do not allow an order. |
| `OrderRefused` | Contabo refused the order. The message shows the reason. |
| `InstallFailed` | The installation failed 3 times, or the server made no progress for 1 hour. The message shows the reason. After 3 failed installations, the server has the tag `cas-quarantine`. |

After an error, the Cluster Autoscaler deletes the machine and tries again later.

**Free a server from quarantine.** Check the server in the Customer Control Panel. Then remove the tag `cas-quarantine` and add the tag `cas-free`.

**Remove a node group.** First, delete the pods that need the nodes of the group and wait until the autoscaler released every node. Then remove the group from `nodeGroups`. If you remove the group first, its nodes keep running, and Contabo bills their servers until you put the group back.

**A server without a machine.** Every 10 minutes, the autoscaler looks for servers of the cluster that have no `ContaboMachine` object. After 1 hour, the autoscaler erases, cancels and frees such a server. The object has a name like `orphan-203873840`. If the node of the server still runs in the cluster, the autoscaler leaves the server alone, because the node can hold running pods. Drain and delete the node, and the autoscaler then releases the server.

**Uninstall the autoscaler.** First, delete the pods that need the autoscaler nodes and wait until the autoscaler released every node. Then run `helm uninstall`. The uninstall keeps the `ContaboMachine` objects and their definition, because a deleted `ContaboMachine` object releases its server.

## Limits

- The autoscaler works only with Talos Linux.
- One node group holds servers of one product in one region.
- All live tests used Cloud VPS servers. Nobody has tested the autoscaler with dedicated servers (VDS, the products `V8`, `V9`, `V10`, `V11` and `V16`). The autoscaler orders the private networking add-on `1489` for a VDS and the add-on `1477` for a Cloud VPS, because Contabo drops an add-on id of the other product family without an error. A server that you add to the pool yourself needs the add-on of its own family. Before you use a VDS node group, check that the autoscaler can take back a cancellation of a VDS, and compare `install.disk` with the name of the disk.
- The autoscaler removes all file systems from a released server, but the autoscaler does not write over every block of the disk. Share a pool only between clusters whose administrators trust each other.
- Do not keep data only on the disk of an autoscaler node, for example a Longhorn replica. The autoscaler erases the disk when the node leaves the cluster. Give the node group a taint to keep such pods away.
- Do not send public traffic to an autoscaler node. The nodes and their public addresses change.
- The Contabo API has no limited credentials. Everybody who can read the Secret `contabo-api` can buy, cancel and erase every server of the account.
- Contabo limits how often a person or a program can reinstall a server in one day. Contabo does not publish the limit. A cluster that grows and shrinks many times a day can reach the limit, so keep `scale-down-unneeded-time` at 30 minutes or more.
- The call that takes back the cancellation of a server is not in the public API documentation of Contabo. The Customer Control Panel uses the same call. Contabo can change the call at any time. If the call fails, the autoscaler returns the server to the pool and chooses another server.

The page [Design: a cluster autoscaler for Contabo](design/cluster-autoscaler.md) explains why the autoscaler works this way.
