# ankra-cloud-csi

The Kubernetes CSI driver `csi.ankra.cloud` for [Ankra Cloud](https://cloud.ankra.app) block storage. Clusters running
on Ankra Cloud servers get persistent volumes backed by Ankra Cloud storages: dynamic provisioning per storage tier,
hot-plug attach and detach, online expansion, snapshots, restore from a snapshot and clones. The driver talks only to
the public Ankra Cloud API, with a customer API token.

The driver is in preview. Full documentation: <https://cloud.ankra.app/docs/kubernetes-csi>.

The repository also holds `cosi.ankra.cloud`, a COSI driver that provisions S3 buckets on Ankra Cloud object storage
from `BucketClaim`s: see [Object storage (COSI)](#object-storage-cosi).

## Quick start

```bash
helm repo add ankra https://ankraio.github.io/ankra-charts
helm repo update
helm install ankra-cloud-csi ankra/ankra-cloud-csi -n kube-system --set api.token=<token>
```

`<token>` is an Ankra Cloud API token whose user can operate storages (**Settings → API tokens** in the console). For production,
keep the token out of Helm values and point the chart at a Secret you manage:

```bash
kubectl -n kube-system create secret generic ankra-cloud-csi-api --from-literal=token=<token>
helm install ankra-cloud-csi ankra/ankra-cloud-csi -n kube-system --set api.existingSecret=ankra-cloud-csi-api
```

The chart is also published as an OCI artifact:

```bash
helm install ankra-cloud-csi oci://share.ankra.cloud/charts/ankra-cloud-csi --version 0.3.4 -n kube-system \
  --set api.existingSecret=ankra-cloud-csi-api
```

Or apply the rendered manifests (create the Secret above first):

```bash
kubectl apply -f https://raw.githubusercontent.com/ankraio/ankra-cloud-csi/main/deploy/ankra-cloud-csi.yaml
# Needs the snapshot CRDs and snapshot-controller (github.com/kubernetes-csi/external-snapshotter):
kubectl apply -f https://raw.githubusercontent.com/ankraio/ankra-cloud-csi/main/deploy/volumesnapshotclass.yaml
```

Then claim a volume:

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: data
spec:
  accessModes: ["ReadWriteOnce"]
  storageClassName: ankra-default
  resources:
    requests:
      storage: 10Gi
```

## What gets installed

- The `CSIDriver` object `csi.ankra.cloud`.
- A controller Deployment: the driver with the external-provisioner, -attacher, -resizer and -snapshotter sidecars
  and a liveness probe. Every sidecar elects a leader, so `controller.replicas` above 1 runs warm standbys; the chart
  then adds a PodDisruptionBudget (`maxUnavailable: 1`) and a preferred podAntiAffinity on the hostname.
- A node DaemonSet: the driver, node-driver-registrar and a liveness probe. It uses the host network, so the metadata
  service sees the server's own address. The liveness probe's HTTP endpoint is therefore a port on the node: it
  listens on `127.0.0.1:9809` only, and the kubelet, which probes from the node's own network namespace, asks it
  there.
- RBAC for both, and a namespaced Role for the `CSIStorageCapacity` objects while `capacity.enabled`.
- The StorageClasses `ankra-default` (default), `ankra-standard`, `ankra-maxiops`, `ankra-hdd` and `ankra-local-nvme`.
  All bind on first consumer. `ankra-default` names no tier: each volume gets its zone's default storage tier
  (`default_storage_tier` of `GET /v1/zones/{zone}/capabilities`), which is `local-nvme` in a zone without Ankra
  Storage.
- The `ankra-snapshots` VolumeSnapshotClass, when the cluster serves `snapshot.storage.k8s.io/v1`. The chart does not
  install the snapshot CRDs or the snapshot-controller.

Only single-node writer (ReadWriteOnce) is supported, in `Filesystem` and `Block` volume mode.

## Storage capacity

With `capacity.enabled` (the default) the controller's external-provisioner publishes a `CSIStorageCapacity` in the
release namespace for every node and StorageClass, and the scheduler binds a `WaitForFirstConsumer` claim only to a node
whose capacity fits it. For `local-nvme` (and a class without a tier where the zone's default is `local-nvme`) the
capacity is what the Ankra Local pool of the node's compute node still takes: the API computes it with the same rule
that refuses a volume with `409 the node's Ankra Local pool takes no new volumes` (the pool's used thresholds and its
overcommit ratio, 1.5 times by default), so a node with a full pool is filtered out instead of chosen. Other tiers are
not limited per node and report the largest volume the API takes.

What it does not cover:

- The pool belongs to the compute node (the host), and several servers can run on one host, of this cluster or of
  others. Each of their Kubernetes nodes reports the whole room of the shared pool, so two claims scheduled at once onto
  two nodes on one host can both fit the published room while only one fits the pool. The API refuses the second
  volume with 409, and external-provisioner retries the claim.
- The capacity is as old as the last poll (`capacity.pollInterval`) plus the driver's cache (`capacity.cacheTTL`), and
  the scheduler does not count claims it has bound but not yet provisioned. A burst of claims onto one node can still
  overrun its published room.
- A node whose capacity was never published (a new node while the API cannot be reached) takes no new claims of these
  classes until it is.

## Values

| Value | Default | Description |
| --- | --- | --- |
| `api.url` | `https://cloud.ankra.app` | The Ankra Cloud API's base URL. |
| `api.existingSecret` | `""` | A Secret holding the API token. The chart creates one from `api.token` when empty. |
| `api.existingSecretKey` | `token` | The key of the token in the Secret. |
| `api.token` | `""` | An API token. Prefer `api.existingSecret`. |
| `api.caBundle.existingSecret` | `""` | A Secret with a PEM CA bundle for a privately signed API certificate. |
| `api.caBundle.key` | `ca.crt` | The key of the bundle in that Secret. |
| `defaultZone` | `""` | Zone of volumes created without a topology; empty reads the controller's own zone. |
| `image.repository` | `share.ankra.cloud/library/ankra-cloud-csi` | The driver image (linux/amd64, linux/arm64). |
| `image.tag` | the chart's `appVersion` | An immutable tag: `v<semver>` or `sha-<commit>`. |
| `image.pullPolicy` | `IfNotPresent` | |
| `imagePullSecrets` | `[]` | |
| `sidecars.*.image` | pinned by tag and digest | The Kubernetes CSI sidecars. Upgrade them together with the chart. external-provisioner v6 and external-resizer v2 need Kubernetes 1.34 or newer, the chart's `kubeVersion`. |
| `sidecars.*.resources` | 10m CPU and 32Mi (controller sidecars) or 16Mi (node sidecars) requested, memory limit 256Mi or 64Mi | No CPU limit, so a burst of attaches is not throttled. |
| `controller.replicas` | `1` | Each driver process spends its own `apiRequestsPerMinute` budget and the sidecars' leaders may sit in different pods, so with more than one replica set `apiRequestsPerMinute` to a share of the token's limit. |
| `controller.spreadAcrossNodes` | `true` | With more than one replica, a preferred podAntiAffinity on the hostname, unless `controller.affinity` has its own podAntiAffinity. |
| `controller.podDisruptionBudget.enabled` | `true` | A PodDisruptionBudget with `maxUnavailable: 1`, rendered only with more than one replica. |
| `controller.operationTimeout` | `5m` | How long one CSI call waits for an API operation. |
| `controller.sidecarTimeout` | `6m` | The sidecars' per-call timeout; above `operationTimeout` so the driver answers first. |
| `controller.leaderElection.leaseDuration`, `.renewDeadline`, `.retryPeriod` | `45s`, `30s`, `5s` | The sidecars' leader leases. A sidecar that cannot renew its lease for `renewDeadline` exits, so a stall of the API server shorter than that costs nothing. A new controller pod waits up to `leaseDuration` for the old lease; a sidecar that restarts in the same pod takes it back at once. |
| `controller.apiRequestsPerMinute` | `0` | The driver's budget of Ankra Cloud API requests a minute; `0` spends 80% of the limit the API reports for the token. See [API rate limit](#api-rate-limit). |
| `controller.attacherWorkers` | `50` | How many attaches and detaches external-attacher runs at once. |
| `controller.resources`, `.nodeSelector`, `.tolerations`, `.affinity`, `.priorityClassName` | see `values.yaml` | Scheduling of the controller. |
| `capacity.enabled` | `true` | Storage capacity tracking: the CSIDriver's `storageCapacity` and external-provisioner's `--enable-capacity`. |
| `capacity.pollInterval` | `30s` | How often external-provisioner asks the driver for every node's capacity again. |
| `capacity.cacheTTL` | `10s` | How long one API read of a node's capacity answers its StorageClasses; keep it below `pollInterval`. |
| `node.kubeletDir` | `/var/lib/kubelet` | The kubelet's root directory. |
| `node.maxVolumesPerNode` | `15` | Volumes one server can attach: 16 storage devices less its boot storage. |
| `node.healthz.port` | `9809` | The node liveness probe's port on the node. |
| `node.healthz.bindAddress` | `127.0.0.1` | The address it listens on and the kubelet probes; `""` listens on every interface of the node. |
| `node.resources`, `.nodeSelector`, `.tolerations`, `.priorityClassName` | see `values.yaml` | Scheduling of the node plugin. |
| `storageClasses` | the zone default and four tiers | `name`, `tier` and `default` per StorageClass; an empty `tier` is the zone's default tier. |
| `storageClassDefaults.reclaimPolicy` | `Delete` | |
| `storageClassDefaults.allowVolumeExpansion` | `true` | |
| `storageClassDefaults.fsType` | `ext4` | `ext4` or `xfs`. |
| `volumeSnapshotClass.enabled` | `true` | Rendered only when the snapshot API is served. |
| `volumeSnapshotClass.name` | `ankra-snapshots` | |
| `volumeSnapshotClass.default` | `true` | |
| `volumeSnapshotClass.deletionPolicy` | `Delete` | |

The binary reads these environment variables, which the chart sets:

| Variable | |
| --- | --- |
| `ANKRA_CLOUD_API_URL` | The API's base URL. Required. |
| `ANKRA_CLOUD_TOKEN` | An API token that may operate storages. Required. |
| `ANKRA_CLOUD_CA_BUNDLE` | A PEM file of extra roots. Optional. |
| `ANKRA_CLOUD_ZONE` | The controller's default zone (`--default-zone`). Optional. |
| `ANKRA_CLOUD_SERVER_ID` | Skips the metadata service on the node (`--server-id`). Optional. |

## How it maps to the API

| CSI | Ankra Cloud |
| --- | --- |
| Volume id | Storage id. The CSI volume name (`pvc-…`) is the storage title, the idempotency key: `CreateVolume` lists storages and reuses the one with that title. Storages have no labels yet; `csi.ankra.cloud/volume-name` is sent once they do. |
| `CreateVolume` | `create_storage`: size rounded up to whole GiB (at least 1, at most 4096), `tier` from the StorageClass (left out when the class names none, so the API uses the zone's `default_storage_tier`), zone from `topology.ankra.cloud/zone`. A new `local-nvme` (or zone-default) volume sends `placement.server_id` = the scheduled node's server, so the storage lands on the compute node that runs it. A snapshot source sends `source_snapshot_id`, a volume source `source_storage_id`. A storage is created only by a call that finds none of the name. A storage that failed to provision (`error`) is deleted and the call answers `INTERNAL` once it is gone, so the next call creates it again; a storage that is still being deleted is waited for. While a storage of the name exists that the call can neither return nor confirm deleted, and when the API could not be asked, the answer is `DEADLINE_EXCEEDED`, `ABORTED` or `UNAVAILABLE`: external-provisioner then keeps calling, also for a claim that is gone, so no storage is left behind. |
| `GetCapacity` | `get_server_storage_capacity` (`GET /v1/servers/{id}/storage-capacity`) for the server in the node's `topology.ankra.cloud/node` segment. A tier the API limits per node (`local-nvme`: the room left in the Ankra Local pool of the server's compute node, by the rule `create_storage` refuses with 409) reports that room as the available capacity and the largest volume `create_storage` takes there as the maximum volume size. Other tiers, a tier the zone refuses everywhere and a server the API does not know report 4096 GiB. A class without a tier reads the zone's default tier. One read answers a node's classes for `capacity.cacheTTL`. |
| `DeleteVolume` | `delete_storage`, then waits until the storage is gone; a missing storage is success, a storage that is already being deleted is waited for, an attached one is `FAILED_PRECONDITION`. |
| `ControllerPublishVolume` | `attach_storage` to the node's server (hot-plug), waits for the operation. Returns the device serial in the publish context. An operation still working on the storage (an attach a timed-out call left running) is waited for first. The attaches and detaches of one server run at once, as the API runs them; an attach refused with 409 while an operation holds the server (a start, stop, reboot, resize, ...) waits for that operation and is sent again. |
| `ControllerUnpublishVolume` | `detach_storage` (hot-unplug); a missing or elsewhere-attached storage is success. Waits and retries like `ControllerPublishVolume`. |
| `ControllerExpandVolume` | `resize_storage` while attached (online); `node_expansion_required` for file system volumes. |
| `CreateSnapshot` / `DeleteSnapshot` / `ListSnapshots` | `create_snapshot`, `delete_snapshot`, `get_snapshot`, `list_storage_snapshots`. Snapshot names are snapshot titles; listing all snapshots walks every storage. |
| `NodeGetInfo` | Node id = server id from `http://[fd00:ec2::254]/latest/meta-data/instance-id`, then `http://169.254.169.254/…`; the zone from `get_server`. Topology: zone and `topology.ankra.cloud/node` = server id. At most 15 volumes (16 storage devices per server less the boot storage). |
| `NodeStageVolume` | Waits for `/dev/disk/by-id/virtio-<serial>` (serial = the first 20 characters of the storage id), formats it ext4 (default) or xfs when blank, mounts it at the staging path. Block volumes are not staged. |
| `NodePublishVolume` | Bind mount of the staging path (or of the device, for block volumes) at the target path, `ro` when read-only. |
| `NodeExpandVolume` | `resize2fs` or `xfs_growfs`. |
| `NodeGetVolumeStats` | `statfs` bytes and inodes; the device size for block volumes. |

Only single-node writer (ReadWriteOnce) is supported, in `Filesystem` and `Block` volume mode.

API errors become gRPC codes: 400 `INVALID_ARGUMENT`, 401 `UNAUTHENTICATED`, 403 `PERMISSION_DENIED`, 404
`NOT_FOUND`, 409 `FAILED_PRECONDITION`, 422 (quota, no free device slot) `RESOURCE_EXHAUSTED`, 429, 500, 502-504 and
a call that got no answer `UNAVAILABLE`, a failed operation `INTERNAL`. Two calls for the same volume at once answer
`ABORTED`.

### API rate limit

The API limits each token to a number of requests a minute (600 for an API token) and answers 429 past it. One token
serves the controller and every node, and a busy cluster (CI, where nearly every pipeline step creates, attaches,
detaches and deletes a volume) reaches that limit. The driver keeps inside it:

- Every request goes through one budget per process, 80% of the limit the API reports in `X-RateLimit-Limit` (or
  `controller.apiRequestsPerMinute`). Reads leave a quarter of the burst to writes, so polls never hold up an attach.
- When `X-RateLimit-Remaining` says the window is nearly spent (someone else uses the token too), every request waits
  for `X-RateLimit-Reset`. A 429 pauses every request for its `Retry-After`, then the refused request is sent again:
  the API refuses before it does anything, so this is safe for every method.
- One `list_operations?active=true` every `--operation-poll-interval` (2 s) answers for every operation the driver
  waits for; an operation is read once, after it leaves that list. Without the list (an older API, a token that may not
  read it) each operation is read per interval. Five failed rounds in a row end the waits with the API's error.
- Concurrent `CreateVolume` calls share listings of the account's storages: the running one when it started after the
  call took the volume's name lock, otherwise the one that starts when it ends, so the check for a storage of the
  volume's name stays exact and a burst makes at most two listings at a time. A server read proves the server for 5
  minutes.
- An operation still working on a storage (an attach or detach a timed-out call left running) is waited out before the
  storage's server is trusted; when it cannot be watched to its end, the call answers `UNAVAILABLE` and is asked again.

### Topology and WaitForFirstConsumer

Every StorageClass binds on first consumer. The external-provisioner then passes the scheduled node's topology first
in `preferred`, so the storage is created in that node's zone. A `local-nvme` (Ankra Local) volume lives on one
compute node's own disks, so the driver creates it with `placement.server_id` = the server id of the scheduled node,
which puts the storage on the compute node that runs that server, and reports `topology.ankra.cloud/node` = that
server id; Kubernetes then only ever schedules the volume's pods onto that node. A clone stays on its source's node. A `local-nvme` request without a node in
its topology (an `Immediate` StorageClass) is refused with `INVALID_ARGUMENT`.

### Operations the API is still gaining

Snapshots (`create_snapshot`, `list_storage_snapshots`, `get_snapshot`, `delete_snapshot`) are called in
`internal/cloud/pending.go`. Each call names its operationId: when the regenerated
client (`make sync-client`) knows the operation, it goes through `ankraapi.Client.Call` with the specification's method and
path, otherwise it is a plain HTTP request to the route the API documents. Everything else uses the typed generated client.
The device serial is derived from the storage id until the generated `Storage` carries `device_serial`.

## Object storage (COSI)

The repository also builds `cosi.ankra.cloud`, a [COSI](https://github.com/kubernetes-sigs/container-object-storage-interface)
(Container Object Storage Interface, API `objectstorage.k8s.io/v1alpha1`) driver for Ankra Cloud object storage. A
`BucketClaim` gets an S3 bucket in an Ankra Cloud zone; a `BucketAccess` gets a Secret with the S3 endpoint and a key
for it, which a pod mounts or reads. Like the CSI driver, it talks only to the public Ankra Cloud API with a customer
API token, and to the zone's S3 endpoint.

It is a separate chart, `charts/ankra-cloud-cosi`, with its own image (`share.ankra.cloud/library/ankra-cloud-cosi`)
and version: COSI needs its CRDs and controller installed first, a cluster can use either driver without the other,
and the COSI API is still alpha.

### Install

1. The COSI CRDs and controller, release v0.2.2 (the last release of the `v1alpha1` API, which the driver and its
   pinned sidecar speak), from the `cosi-controller` chart in Ankra's chart catalogue. It pins the controller image by
   digest and keeps the CRDs on uninstall, because deleting a CRD deletes every claim and access of its kind:

   ```bash
   helm repo add ankra https://ankraio.github.io/ankra-charts
   helm install cosi-controller ankra/cosi-controller --version 0.2.2 \
     -n container-object-storage-system --create-namespace
   ```

   A cluster without Helm can apply `deploy/cosi-controller` instead, the upstream install at the same tag with the
   same pinned image (`kubectl apply -k 'https://github.com/ankraio/ankra-cloud-csi//deploy/cosi-controller?ref=main'`).
   Use one or the other: both create the same objects.

2. The driver, with an API token whose user can operate object storage. It reads the token the same way as the CSI
   chart, so the CSI driver's Secret serves both:

   ```bash
   helm install ankra-cloud-cosi oci://share.ankra.cloud/charts/ankra-cloud-cosi --version 0.3.2 -n kube-system \
     --set api.existingSecret=ankra-cloud-csi-api --set bucketClass.zone=<zone>
   ```

   Or apply `deploy/ankra-cloud-cosi.yaml` (the chart rendered with `api.existingSecret=ankra-cloud-csi-api`, no
   classes). The chart runs one Deployment: the driver and the upstream `objectstorage-provisioner-sidecar`
   (`registry.k8s.io/sig-storage/objectstorage-sidecar:v0.2.2`, pinned by digest) over a unix socket, with the RBAC
   the sidecar needs.

### Classes and claims

The chart creates the `ankra-objects` BucketClass when `bucketClass.zone` is set, and the `ankra-objects-key`
BucketAccessClass unless `bucketAccessClass.enabled=false`. Written by hand they are:

```yaml
apiVersion: objectstorage.k8s.io/v1alpha1
kind: BucketClass
metadata:
  name: ankra-objects
driverName: cosi.ankra.cloud
deletionPolicy: Delete
parameters:
  zone: fsn1                # required: the Ankra Cloud zone of the buckets
  # bucketNamePrefix: team-a  # optional, 1 to 24 characters of a-z, 0-9 and '-'
---
apiVersion: objectstorage.k8s.io/v1alpha1
kind: BucketAccessClass
metadata:
  name: ankra-objects-key
driverName: cosi.ankra.cloud
authenticationType: Key
```

A workload claims a bucket and access to it:

```yaml
apiVersion: objectstorage.k8s.io/v1alpha1
kind: BucketClaim
metadata:
  name: uploads
spec:
  bucketClassName: ankra-objects
  protocols: ["S3"]
---
apiVersion: objectstorage.k8s.io/v1alpha1
kind: BucketAccess
metadata:
  name: uploads
spec:
  bucketClaimName: uploads
  bucketAccessClassName: ankra-objects-key
  credentialsSecretName: uploads-s3
  protocol: S3
```

The sidecar writes the Secret `uploads-s3` with one key, `BucketInfo`, a JSON document whose `spec.secretS3` holds
`endpoint`, `region` (`us-east-1`; the endpoints accept SigV4 signed with any region name), `accessKeyID` and
`accessSecretKey`, and whose `spec.bucketName` is the bucket's name (see the limitations for when it is not). Use
path-style addressing. When the zone's endpoint has a certificate from a private CA (`certificate_authority` of
`GET /v1/object-storage`), the workload must trust that CA itself: COSI's credential format has no field for it.

### What a key opens

Every BucketAccess of a `cosi.ankra.cloud` BucketAccessClass gets an S3 key of its own. The object store itself holds it
to the access's bucket: it reads, writes, lists and deletes objects there, and is refused every other bucket, listing or
creating buckets, and the bucket's own settings. Deleting the BucketAccess revokes the key at once; the objects stay.
The account's own key, which opens every bucket, stays with the driver.

- The key cannot set an ACL, and an upload that makes its object public with a canned ACL or a grant header is refused.
  The store does not check those on a copy, on starting a multipart upload, or on a browser (POST) upload, so whoever
  holds the key can still make objects of its bucket readable by anyone, and they stay so after the key is revoked.

- The credentials Secret is written into the BucketAccess's namespace, so everyone who can read Secrets there can read
  that bucket's key.
- Creating a BucketAccess needs `create` on `bucketaccesses` (API group `objectstorage.k8s.io`), which Kubernetes'
  built-in `admin` and `edit` roles do not include. It names a BucketClaim in its own namespace, but COSI v0.2.2 lets a
  BucketClaim in any namespace take over an existing Bucket by name (`existingBucketName`). Bucket names hold a random
  UID, so allow `get` and `list` on the cluster-scoped `buckets` only to those who may open every bucket COSI made, and
  `create` on them only to cluster admins.
- **Secrets granted before chart 0.3.0** hold the account's own key in the zone, and deleting their BucketAccess does
  not revoke it. Create each of those BucketAccesses again, then rotate the account's key with
  `rotate_object_storage_keys` (`POST /v1/object-storage/{zone}/rotate-keys`). Keys to one bucket survive the rotation.

The driver's own RBAC can create, read, update and delete Secrets by name in every namespace (the sidecar writes the
credentials Secret wherever the BucketAccess is) but cannot list or watch them.

### Keys whose BucketAccess is gone

The COSI v0.2.2 sidecar asks the driver for a key before it puts its finalizer on the BucketAccess, and records the
key's name (the account id) after that. A BucketAccess deleted while its key is being made, or between a grant that
failed after the key was made and its retry, is gone at once, and the sidecar never asks to revoke the key. One deleted
after the finalizer but before the account id was recorded is revoked with no account id. Either way the key would keep
working and count against the zone's 500.

So the driver names each key after its BucketAccess's UID and this installation, `ba-<uid>-<tag>` (the tag is 12 hex
digits of a hash of the UID of the driver's service account), and every 10 minutes (`-reap-interval`) revokes:

- every key whose BucketAccess is being deleted (the UID in its name is of a BucketAccess in this cluster);
- every key of this installation whose BucketAccess is gone, once it is 10 minutes old.

Keys of another cluster on the same account, and keys named `ba-<uid>` alone (driver 0.2.0 named them so), are left
alone when their BucketAccess is not in the cluster: nothing says whose they are. A revoke with no account id revokes
the keys to its bucket that no BucketAccess needs at once. While a grant of a key runs, a revoke of the same key is
`ABORTED` and retried after it, and a grant that arrives after its key was revoked is refused, so neither order leaves a
key behind. The driver lists BucketAccesses with its service account, which the chart's ClusterRole already lets list
them; outside a pod it does neither and names keys `ba-<uid>`.

### How it maps to the API

| COSI | Ankra Cloud |
| --- | --- |
| `DriverGetInfo` | The driver name `cosi.ankra.cloud`. |
| `DriverCreateBucket` | `enable_object_storage` (`POST /v1/object-storage`, idempotent) in the class's `zone`, then S3 `CreateBucket` with the zone's key. The bucket name is the account's `bucket_prefix` (zones on the single-node S3 server require it), then `bucketNamePrefix`, then the COSI bucket name: lowercased, any other run of characters outside a-z, 0-9 and single dots turned into `-`, and over 63 characters shortened to its start plus a hash, so retries derive the same name. `BucketAlreadyOwnedByYou` (or `BucketAlreadyExists` for a bucket the key can open) is success; a name another account holds is `FAILED_PRECONDITION`. The bucket id is `<zone>/<bucket name>`. |
| `DriverDeleteBucket` | S3 `DeleteBucket`. A missing bucket, or a zone without object storage, is success; a bucket that still holds objects is `FAILED_PRECONDITION` and is never emptied by the driver. The sidecar retries until someone empties it. |
| `DriverGrantBucketAccess` | `create_object_storage_bucket_key` (`POST /v1/object-storage/{zone}/bucket-keys`) named after the access and the installation (`ba-<uid>-<tag>`), so a retry, also after a timeout, gets the same key. Returns it as `s3` credentials with the key's name as the account id. Only `authenticationType: Key`; `IAM` is `UNIMPLEMENTED`. A zone on the single-node S3 server is `FAILED_PRECONDITION`, and so is a key the driver revoked. |
| `DriverRevokeBucketAccess` | `revoke_object_storage_bucket_key` (`DELETE /v1/object-storage/{zone}/bucket-keys/{name}`) of the account id, and of its untagged `ba-<uid>`. A key that is gone is success; one whose grant is running is `ABORTED`. With no account id, the keys to the bucket that no BucketAccess needs (see above). |
| (every 10 minutes) | `list_object_storage` and `list_object_storage_bucket_keys`, then the cluster's BucketAccesses, then `revoke_object_storage_bucket_key` of the keys whose BucketAccess is being deleted or gone (see above). |

API errors map to gRPC codes as for the CSI driver, plus 402 (no payment method) as `FAILED_PRECONDITION`.

### Limitations

- **No keys on single-node zones.** Only replicated object storage (backend `rgw`) can hold a key to one bucket. In a
  zone on the single-node S3 server (backend `ankra-s3-single`) buckets are created and deleted, and a BucketAccess is
  refused.
- **500 keys per zone.** An account has at most 500 bucket keys in a zone. Keys of BucketAccesses that are gone are
  revoked (see above), except those named `ba-<uid>` alone.
- **No bucket quotas.** Buckets share the account's quota in the zone (`quota_bytes`); there is no per-bucket size
  limit.
- **Deletion needs an empty bucket.** With `deletionPolicy: Delete`, a bucket is deleted only once it is empty. Use
  `Retain` to keep buckets after their claims are gone.
- **The bucket name in BucketInfo.** COSI `v1alpha1` writes the Kubernetes Bucket object's name into
  `BucketInfo.spec.bucketName`, not the bucket id the driver returns. The two are the same unless the zone requires a
  `bucket_prefix` (the single-node S3 server), the class sets `bucketNamePrefix`, or the name is longer than 63
  characters. In those cases read the real name from the Bucket's `status.bucketID` (after `<zone>/`) and pass it to
  the workload yourself.
- **Brownfield buckets.** A BucketClaim of an existing bucket (`existingBucketName`) needs a Bucket whose
  `existingBucketID` is `<zone>/<bucket name>`.

## Images and releases

Images are multi-arch (linux/amd64, linux/arm64) and published to the public registry `share.ankra.cloud`, pullable
without credentials:

- `share.ankra.cloud/library/ankra-cloud-csi:v<semver>` for each release, `:sha-<commit>` for each commit on main.
  Tags are immutable; there is no `latest`.
- `share.ankra.cloud/base/ankra-cloud-csi-base`: the Wolfi base with the file system tools the node plugin runs
  (`build/base.apko.yaml`).
- `share.ankra.cloud/library/ankra-cloud-cosi:v<semver>` and `:sha-<commit>`: the COSI driver, versioned by
  `charts/ankra-cloud-cosi`, on `share.ankra.cloud/base/ankra-cloud-cosi-base` (CA certificates only,
  `build/cosi-base.apko.yaml`).

Each image carries an SPDX SBOM in the registry. The chart is published to the Helm repository
`https://ankraio.github.io/ankra-charts` and to `oci://share.ankra.cloud/charts`.

CI runs on [Ankra Pipelines](.ankra/pipeline.yaml): go vet, the unit tests, the csi-sanity suite, golangci-lint,
govulncheck and the chart gates on every push and pull request; the image builds on every pull request; publishing on
main, where a commit that sets a new `appVersion` in a chart is the release of that driver. See [CHANGELOG.md](CHANGELOG.md) for
what each release changed.

## Layout

| Path | What |
| --- | --- |
| `cmd/ankra-cloud-csi` | The binary: `-mode controller`, `-mode node` or `-mode all`. |
| `cmd/ankra-cloud-cosi` | The COSI driver binary (listens on `COSI_ENDPOINT`). |
| `internal/cosi` | The COSI identity and provisioner services, bucket and key naming, the reaper of keys whose BucketAccess is gone with its BucketAccess lister, and the S3 client (AWS SDK for Go v2). |
| `internal/driver` | Identity, controller and node services; `Host` is the node's mounts and disks (`HostOS` uses `k8s.io/mount-utils`). |
| `internal/cloud` | `API`, the narrow interface over the calls the driver makes, and `Client`, its implementation. |
| `internal/cloud/cloudfake` | The in-memory API the unit tests and csi-sanity run against. |
| `internal/ankraapi` | The Ankra Cloud API client, generated from `api/openapi.yaml` by `tools/openapigen`. |
| `internal/metadata` | Reads the server id from the metadata service. |
| `charts/ankra-cloud-csi` | The Helm chart. |
| `charts/ankra-cloud-cosi` | The COSI driver's Helm chart. |
| `deploy/` | Plain manifests rendered from the charts (`make manifests`), and `deploy/cosi-controller`, the pinned COSI controller install. |
| `build/`, `hack/image.sh`, `.ko.yaml` | The image build. |

## Develop

```bash
make vet test        # go vet, the unit tests, csi-sanity, and the check that the API client is current
make sanity          # the csi-sanity suite on its own (in-process, fake API, fake mounter)
make lint            # golangci-lint v2
make helm-lint       # helm lint, helm template, and a check that deploy/ matches the chart
make manifests       # re-render deploy/
make sync-client     # refresh api/openapi.yaml from https://cloud.ankra.app/docs/openapi.yaml and regenerate the client
make image           # build the multi-arch image without pushing (needs apko and ko)
```

`make sync-client OPENAPI_SPEC=<path>` regenerates from a local copy of the OpenAPI document instead of the published
one. See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

Apache License 2.0. See [LICENSE](LICENSE).
