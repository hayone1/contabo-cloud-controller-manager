# Design: a cluster autoscaler for Contabo

**Status: built.** The page [Cluster autoscaler for Contabo](../autoscaler.md) explains how to install and use the autoscaler. This page explains why the autoscaler works this way.

This page describes how a Kubernetes cluster on Contabo can add and remove worker nodes by itself. The design reuses Contabo servers that are already paid for before the design buys a new server. A server that a cluster gives back goes into a shared pool, so another cluster in the same Contabo account can use the server later.

The page is for the owner of the account and for people who change the autoscaler. The section "What the live tests showed" lists how the Contabo API behaves, because the public documentation of Contabo does not explain several of these points.

## Goals

- The cluster adds a worker node when pods cannot be scheduled, and the cluster removes a worker node when the node is not needed.
- The autoscaler uses a free server from the pool before the autoscaler buys a new server.
- The autoscaler never changes a server that is not in the pool. Servers that Terraform manages stay out of the pool.
- Two clusters can share one pool, and the two clusters never use the same server at the same time.
- A crash at any step leaves a state that the next start can repair.
- The owner sets a hard limit on what the autoscaler can buy.

## Things that the design does not do

- The design does not scale control plane nodes. etcd needs a fixed set of members, and the Terraform module manages these nodes.
- One node group holds servers of one product in one region only.
- The design does not move pods with local data. A node group for the autoscaler should only run pods that can move.

## Words used on this page

| Word | Meaning |
|------|---------|
| Server | A Contabo instance (a VPS or a VDS). |
| Pool | All servers that have the tag `cas-pool`. "cas" stands for "Contabo autoscaler". |
| Free server | A pool server that no cluster uses. |
| Member | A pool server that is a node of a cluster. |
| Node group | A set of members with the same product, region, labels and taints. Example: `v154-eu`, the product `V154` in the region `EU`. |
| Cancelled server | A server with a cancel date. Contabo keeps the server and bills the server until the cancel date. Contabo deletes the server on the cancel date. |
| Revoke | To take back a cancellation. The server then stays after the old cancel date, and Contabo bills the server again. |

## How the parts work together

The design uses the upstream [Kubernetes Cluster Autoscaler](https://github.com/kubernetes/autoscaler/tree/master/cluster-autoscaler) without changes. The Cluster Autoscaler decides when a node group must grow or shrink. The Cluster Autoscaler can call an external cloud provider through gRPC (the provider `externalgrpc`). A new program, `contabo-autoscaler-provider`, is that external provider. `contabo-autoscaler-provider` does all the work with the Contabo API and with Talos.

```
 Cluster Autoscaler                 contabo-autoscaler-provider                Contabo API
 (upstream image)     --gRPC-->     (new program in this repository)  ----->   instances, tags,
 decides: "add 1 node                - keeps a ContaboMachine object             private networks,
 to v154-eu"                           for each wanted node                      firewalls, orders
                                     - claims, prepares, joins and
                                       releases the servers            ----->   Talos API of the new
                                                                                 node (port 50000)
```

`contabo-autoscaler-provider` lives in this repository as a second program. The program shares the Contabo API client in `internal/contabo` with the cloud controller manager.

### The ContaboMachine object

`contabo-autoscaler-provider` keeps one Kubernetes object of the kind `ContaboMachine` for each node that the Cluster Autoscaler wants. The object is the memory of the provider: the object records the chosen server, the current step and every error. Kubernetes stores the object, so the record survives a crash of the provider.

The target size of a node group is the number of `ContaboMachine` objects of the group that are not being deleted. The Cluster Autoscaler reads this number through `NodeGroupTargetSize`.

## Tags and the state of a server

Contabo tags have only a name and a color. A tag is assigned to a server with a separate API call. The design uses these tags:

| Tag | Meaning |
|-----|---------|
| `cas-pool` | The autoscaler may manage the server. The autoscaler never changes a server without this tag. |
| `cas-free` | No cluster uses the server. |
| `cas-cluster-<cluster>` | The cluster `<cluster>` uses the server. Example: `cas-cluster-codejourney`. |
| `cas-cancelled` | A hint for people: the server has a cancel date. |
| `cas-quarantine` | The autoscaler failed several times with the server. A person must check the server. The autoscaler does not use the server until a person removes the tag. |

The display name of a server holds one more value: the claim token, for example `cas-codejourney-tqlt9i-f92bd387`. The token holds the name of the cluster, the time of the claim and a random part. Contabo accepts only letters, digits, spaces and hyphens in a display name. The section "Claim a free server" explains the claim token.

### Cancellation: the API is the truth, the tag is a hint

Every server in the Contabo API has the field `cancelDate`. The field is empty when the server is not cancelled. The autoscaler always decides with `cancelDate`, not with the tag `cas-cancelled`. A person can cancel a server or revoke a cancellation in the Contabo control panel, and the tag would then be wrong. The tag `cas-cancelled` only helps people to filter the server list in the control panel. The autoscaler adds the tag after a cancellation and removes the tag after a revoke. On every run, the autoscaler also corrects a tag that does not match `cancelDate`.

### Rules when tags disagree

Tag changes are not atomic. A crash between two tag calls can leave a server with both `cas-free` and `cas-cluster-<cluster>`, or with neither tag. These rules give every combination one meaning:

1. A server with a `cas-cluster-<cluster>` tag belongs to that cluster, also when the server has `cas-free` too. The cluster removes `cas-free` on its next run.
2. A server with two `cas-cluster-*` tags is in a claim race. The section "Claim a free server" decides the winner.
3. A pool server without `cas-free` and without a cluster tag is an orphan. After 1 hour, the autoscaler treats the server as free and wipes the server again.
4. A server with `cas-quarantine` is never used, whatever its other tags are.

Because of rule 1, the autoscaler always adds the new tag first and removes the old tag second.

## Scale up

The Cluster Autoscaler calls `NodeGroupIncreaseSize`. `contabo-autoscaler-provider` creates one `ContaboMachine` object for each new node and then works through these steps for each object. Every step checks first whether the step is already done, so the steps can run again after a crash.

1. **Choose a server.** The provider looks for a pool server with the product and the region of the node group, in this order:
   1. A free server without a cancel date. This server costs nothing extra.
   2. A free cancelled server with a cancel date at least 48 hours in the future (`minRemainingTime`). A server that is too close to its cancel date can disappear before the revoke takes effect.
   3. No server is free: the provider buys a new server (see "Buy a server").
2. **Claim the server.** The provider follows the claim protocol in the next section. If another cluster wins the server, the provider goes back to step 1.
3. **Revoke the cancellation**, if the server has a cancel date. Then the provider reads the server again and checks that `cancelDate` is empty. If the revoke fails, the provider releases the claim, skips the server for 24 hours and goes back to step 1. The provider never uses a server whose cancellation is still active, because Contabo would delete the node on the cancel date.
4. **Prepare the network.** The provider removes the server from any private network and any firewall of another cluster. Then the provider assigns the Contabo firewall for autoscaler nodes and adds the server to the private network of the cluster. The firewall must protect the server before Talos starts, because Talos accepts a configuration from anyone in maintenance mode.
5. **Install Talos.** The provider reinstalls the server with Ubuntu. The user data of the reinstall holds a script that starts Talos from memory. The provider therefore needs no SSH key. The script holds no secret, because Contabo stores the user data. The kernel arguments come from a new Image Factory schematic with the static network settings of the server, because Contabo has no DHCP.
6. **Join the cluster.** The provider waits for the Talos API on port 50000. Then the provider sends the worker configuration with these patches: the host name `cas-<cluster>-<instance id>`, the private address, the labels and taints of the node group, and the provider ID `contabo://<instance id>`. Talos installs itself on the disk and joins the cluster.
7. **Finish.** When the node is `Ready`, the provider marks the `ContaboMachine` object as ready.

A new installation took up to 16 minutes in the tests of the Terraform module. Start the Cluster Autoscaler with `--max-node-provision-time=40m`, so that the Cluster Autoscaler does not give up too early.

## Claim a free server

Two clusters can choose the same free server at the same moment. The Contabo API has no atomic "compare and set" for tags or display names, so the design uses a claim token with a waiting time:

1. Read the server. Continue only if the server is free and the display name holds no claim token from the last 10 minutes.
2. Write a new claim token into the display name, for example `cas-codejourney-tqlt9i-f92bd387`. The random part is new for every claim.
3. Add the tag `cas-cluster-<cluster>`.
4. Wait 15 seconds (`claimSettleTime`).
5. Read the server again. The claim is won only when the display name still holds the same token and no other `cas-cluster-*` tag is on the server.
6. Remove the tag `cas-free`. From now on, no other cluster chooses the server.
7. Before every later step that changes the server (revoke, reinstall, Talos configuration), read the display name again. If another claim token is there, stop at once and treat the claim as lost. If a person wrote another name, the tags still show the owner, and the provider writes the claim token again.

The cluster that loses removes its own cluster tag and chooses another server. The last writer of the display name wins, so two clusters cannot both see their own token after step 5. A very late write can still take the server away after the waiting time. Step 7 catches that case before any harm is done. In the worst case, one scale up fails and the Cluster Autoscaler tries again.

The Contabo API also lists the history of tag assignments (`GET /v1/tags/assignments/audits`). A later version can use the time of each assignment to pick the first claim as the winner.

## Buy a server

The provider buys a server only when no free server fits and the limits of the owner allow the order.

1. Check the limits: `orders.enabled` must be `true`, and the orders of the last 24 hours must be fewer than `orders.maxPerDay`. The provider counts the pool servers with a creation date in the last 24 hours, so a restart does not reset the limit. The pool must also stay at or below `pool.maxServers`. Two clusters that order at the same moment do not see the order of each other, so the pool can then grow 1 server above `pool.maxServers` for each additional cluster.
2. Search for a server with the display name `cas-order-<ContaboMachine uid>`. If such a server exists, an earlier run already bought the server, and the provider uses that server.
3. Write the time of the order into the `ContaboMachine` object, and then send the order. The order holds the product, the region, a period of 1 month, the Ubuntu image, the private networking add-on and the display name `cas-order-<ContaboMachine uid>`.
4. Add the tags `cas-pool` and `cas-cluster-<cluster>` at once. Continue with step 4 of "Scale up".

The provider also records a Kubernetes Event and a metric for every order, so the owner can see every purchase.

A crash between steps 3 and 4 is safe. A new instance can take a few minutes to appear in the instance list. After a crash, the provider therefore searches for the display name of step 2 for 15 minutes before the provider orders again.

## Scale down

The Cluster Autoscaler drains the node and then calls `NodeGroupDeleteNodes`.

1. The provider deletes the `ContaboMachine` object. A finalizer keeps the object in Kubernetes until the last step is done.
2. With the policy `immediate`, the provider cancels the server (see the next section) and adds the tag `cas-cancelled`. The cancellation comes before the wipe, so a wipe that never ends cannot cost another month. Contabo still allows a reinstall of a cancelled server.
3. The provider resets Talos through the Talos API. The reset removes all partitions and file systems from the system disk and turns the server off. If the reset does not work, the provider reinstalls the server with plain Ubuntu instead. A server that never received a worker configuration holds no secrets, but Talos can still wait for a configuration from anyone. The provider therefore reinstalls such a server with Ubuntu too, while the firewall still protects the server. Turning the server off is not enough, because Contabo starts the server again in step 5.
4. The provider deletes the Kubernetes node object.
5. The provider removes the server from the private network and from the firewall of the cluster.
6. The provider adds the tag `cas-free`, writes a neutral display name, and removes the tag `cas-cluster-<cluster>`.
7. The provider removes the finalizer.

The server becomes free only after the cancellation. In the other order, a second cluster could claim the free server and start to use the server, and the first cluster would then cancel the server of the second cluster.

### When to cancel

Contabo bills a server for the whole month in advance. A cancellation takes effect at the end of the paid period. The setting `cancelPolicy` has three values:

- `immediate`: the provider cancels the server at once. A later scale up must revoke the cancellation to use the server again. This value is the default, because an unused server never costs a second month, also when the autoscaler stops working later.
- `beforeRenewal`: the provider keeps the free server without a cancel date. The provider cancels the server only `renewalMargin` (for example 3 days) before the next billing date. A scale up in that time needs no revoke. If the provider does not run at that time, Contabo bills another month.
- `never`: the provider does not cancel servers.

## Failure handling

| What goes wrong | What the provider does |
|-----------------|------------------------|
| The Contabo API returns 429 or 5xx. | The provider tries again with a growing wait time. The client in `internal/contabo` already does this. |
| Contabo refuses an order, for example because the product is not available or the payment fails. | The provider reports the error class `OutOfResources` on the node. The Cluster Autoscaler then pauses the node group and tries another node group. |
| A bought server does not start within 30 minutes. | The provider reports an error. The Cluster Autoscaler deletes the machine, and the provider puts the server into the pool, because the month is paid. |
| The reinstall or the Talos API fails. | The provider tries the step 2 more times. After the third failure, the provider adds `cas-quarantine` and reports the error. |
| The node does not become `Ready` within 15 minutes. | The provider installs the server again, 2 more times at most. The Cluster Autoscaler gives up after `--max-node-provision-time` and deletes the node. The normal scale down path then wipes the server and makes the server free again. The provider chooses another server for the next 24 hours, if there is one. |
| The provider crashes during a step. | On start, the provider reads every `ContaboMachine` object and every pool server and continues each object at its recorded step. |
| Talos takes the configuration, but the provider gets no answer or crashes. | The provider looks for the node in Kubernetes before the provider installs the server again. A working node is never erased. |
| A server of the cluster has no `ContaboMachine` object, or a server of an order appears after the search ended. | After 1 hour, the provider releases the server as in "Scale down". If the node of the server still exists in Kubernetes, the provider only writes a message to its log. |
| Contabo answers that a server does not exist, although the server exists. | The provider compares the answer with the list of all servers. The provider forgets a server only when both answers agree. |
| Contabo confirms an order, but the server never appears. | The provider waits 15 minutes and then reports an error. The provider remembers the order for 24 hours, so the order counts for `orders.maxPerDay`. |
| A server makes no progress for 1 hour, for example because a setting is wrong. | The provider reports the error `InstallFailed`, and the Cluster Autoscaler deletes the machine. |
| The wipe by reinstall does not end within 30 minutes. | The provider records the Event `WipeSlow` and starts the reinstall again. The server is already cancelled at that time. |
| Someone removes a node group from the configuration. | Running nodes of the group stay. The provider releases servers of the group that are not nodes yet. |
| Another cluster wins the claim. | The provider chooses another server. |
| The revoke fails. | The provider skips the server for 24 hours and chooses another server. |
| A member gets a cancel date, for example from a person in the control panel. | The provider revokes the cancellation within 5 minutes. If the revoke fails, the provider tries again and records the Kubernetes Event `CancelledMember` with the cancel date. Contabo deletes the server on that date, and the Cluster Autoscaler then adds another node. |
| A server disappears, for example after its cancel date. | The provider deletes the `ContaboMachine` object and the Kubernetes node object. |
| The API credentials stop working. | Every call fails, and the provider changes nothing. The Cluster Autoscaler sees the errors and stops scaling. |

## Security

- **The worker configuration is a secret.** The worker configuration contains the cluster certificate authority and the join token. The Terraform module stores the configuration in a Kubernetes Secret for the provider. The provider sends the configuration only to the Talos API of the new node. The connection uses TLS, but a new node has no certificate that the provider could check. Someone who controls the network between the 2 servers could therefore read the configuration. The Terraform module and `talosctl apply-config --insecure` have the same limit. The configuration must never go into the user data of a server or into an Image Factory schematic, because Contabo and the Image Factory store these values.
- **Talos maintenance mode is open.** Talos accepts a configuration from anyone during the first minutes after the installation. The provider therefore assigns the Contabo firewall for autoscaler nodes before the provider starts Talos. The firewall must allow port 50000 only from the addresses of the cluster. If the provider gives up a server before the server has its configuration, the provider removes Talos before the server leaves the firewall.
- **A free server holds no data.** The reset in "Scale down" removes all file systems before another cluster can claim the server. The reset asks the disk to discard all data, but Talos does not write over every block. Someone with root access to the raw disk could perhaps still find old data. All clusters of a pool belong to the same Contabo account, so the design accepts this limit.
- **The provider can erase nodes.** The reset needs a talosconfig with the role `os:admin`. Anyone who can read this Secret controls every node of the cluster. The gRPC connection between the Cluster Autoscaler and the provider has no password, so both programs run in one pod and use only the loopback address.
- **The credentials can do everything.** The Contabo API has no limited tokens. The provider uses the same credentials as the cloud controller manager. Anyone with these credentials can buy and cancel servers.

## Fit with the Terraform module

- Servers that Terraform manages never get the tag `cas-pool`, so the autoscaler never touches these servers.
- The module has the optional input `autoscaler`. The module creates the Secrets with the worker configuration and the credentials, and installs the Helm chart.
- The module makes a separate Contabo firewall for the autoscaler nodes. Terraform removes every server that is not in its list from a firewall, so the autoscaler cannot use the firewall of the Terraform nodes. A private network that the module created has the same problem. The module therefore refuses the autoscaler without `private_network.existing_id`.
- The Talos firewall of the Terraform nodes must accept the whole private network, because nobody knows the address of a new node in advance.
- Ingress nodes stay Terraform nodes. The servers of the Contabo load balancer must not change when the autoscaler adds or removes a node.
- Pods with local data, for example Longhorn replicas, must not run on autoscaler nodes. A scale down would then move or lose the data. The node group should carry a taint, or Longhorn should leave the autoscaler nodes out.
- Mail servers need a reverse DNS record that a person sets by hand. Keep the mail server on Terraform nodes.

## What the live tests showed

The tests ran on 2026-12-25 with real Contabo servers of the product `V154` and with a Talos cluster.

1. **Revoke for servers.** The call `DELETE /v1/subscriptions/type/vserver/{tenantId}/{instanceId}/cancel` with the body `{"revokeAddons": true}` takes back the cancellation of a server at once. The Customer Control Panel uses the same call. The call `DELETE /v1/subscriptions/revoke/...` works for load balancers but not for servers. Contabo showed no fee for the revoke.
2. **The billing date.** The call `GET /v1/subscriptions/type/vserver/{tenantId}/{instanceId}` returns the field `chargedThroughDate`, the end of the paid period.
3. **Talos without SSH.** The user data of the Ubuntu image can start Talos. Talos waited for its configuration about 90 to 130 seconds after the reinstall.
4. **Private network after a reinstall.** A reinstall keeps the private network and the private networking add-on. An assignment to a private network starts a stopped server, and so does the removal from a private network.
5. **Rate limits.** Contabo allows 30 requests in a second and 15,000 requests in an hour.
6. **The audit list of tags.** The call `GET /v1/tags/assignments/audits` shows a new assignment within about 2 seconds. The provider does not need the list, because the claim token already decides every race.
7. **Orders.** The API shows a new server at once, but without an IPv4 address. The server runs after about 1 minute. In the first 30 seconds, Contabo answers a new tag on the server with the error 404. The provider tries again until the tag works, and the display name shows the owner until then.
8. **The provider ID.** The Talos cloud controller manager accepts the provider ID `contabo://<instance id>` that `kubelet` sets, and still writes the addresses of the node.
9. **The Helm chart in a cluster.** The Cluster Autoscaler and the provider ran in one pod with the permissions of the chart and with the Pod Security level `restricted`. A cancelled server from the pool became a ready node in 3 minutes and 45 seconds. After the scale down, the provider erased, cancelled and freed the server in about 20 seconds.
10. **A server without a configuration.** The Cluster Autoscaler asked for a node, and a person deleted the `ContaboMachine` object during the installation of Talos. The provider installed Ubuntu behind the firewall and then released the server. The Talos port 50000 was closed afterwards.
11. **A server without a machine.** The server got a new machine that only releases the server. The provider wiped the server and marked the server as free. The test started this step by hand and did not wait 1 hour.
12. **An upgrade of Kubernetes.** `talosctl upgrade-k8s` also upgraded the autoscaler node, and the pods on the node kept running.
