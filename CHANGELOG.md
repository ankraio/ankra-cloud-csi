# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses [Semantic Versioning](https://semver.org/).

## Unreleased

### Fixed

- Chart `ankra-cloud-csi` 0.5.1: the controller's socket directory is an in-memory `emptyDir`. The Cluster Autoscaler never
  removes a node that runs a pod with a disk-backed `emptyDir` (`skip-nodes-with-local-storage`, its default), so an
  autoscaled node pool kept the node the controller landed on. The directory holds only the driver's socket. Deleting
  the pod still deletes it, as before.
- Chart `ankra-cloud-csi` 0.5.0: a stall of the Kubernetes API server or etcd of 10 to 25 seconds no longer
  restarts the four controller sidecars. Each one exits when it cannot renew its leader lease, and with the sidecars'
  defaults (15s lease, 10s to renew) every such stall stopped attach, provisioning, resize and snapshots until they were
  back. The chart now sets a 45s lease and 30s to renew it
  (`controller.leaderElection`). After an upgrade, a drain or a lost node the new controller pod waits up to 45s for
  the old leases, before up to 15s. A sidecar that restarts in the same pod takes its lease back at once.
- `ankra-cloud-cosi`: a key to one bucket is no longer left on the account when its BucketAccess is deleted while the
  key is being granted. The COSI v0.2.2 sidecar puts its finalizer on a BucketAccess and records the key's name only
  after the grant, so such a BucketAccess was gone without a revoke, or revoked with no account id, which the driver
  refused. Keys are now named `ba-<uid>-<tag>` after their BucketAccess and the driver's installation (a hash of its
  service account's UID), and every 10 minutes (`-reap-interval`) the driver revokes the keys whose BucketAccess is
  being deleted, and its own keys whose BucketAccess is gone. A revoke with no account id revokes the bucket's keys no
  BucketAccess needs; a revoke while the same key is being granted is retried after the grant; a grant after its key
  was revoked is refused. It lists BucketAccesses with the RBAC the chart already grants.

### Security

- `ankra-cloud-cosi` v0.2.0, chart `ankra-cloud-cosi` 0.3.0: every BucketAccess gets an S3 key of its own that opens its
  bucket and nothing else, held to it by the object store, and deleting the BucketAccess revokes the key. Before, every
  access got the account's one key in the zone, which opens every bucket of the account there, and revoking did nothing.
  The `ankra-objects-key` BucketAccessClass is created by default again (`bucketAccessClass.enabled: true`). A
  BucketAccess in a zone on the single-node S3 server is refused, since that server has no keys to one bucket.
  **Upgrading:** Secrets granted earlier keep the account's key. Create their BucketAccesses again, then rotate the
  account's key in the zone (`rotate_object_storage_keys`).

- Chart `ankra-cloud-csi` 0.5.0: the six Kubernetes CSI sidecars move to their current releases, pinned by tag
  and digest, clearing CVE-2025-68121 and CVE-2026-33186 (CRITICAL), which every earlier chart carries:
  csi-provisioner v5.2.0 to v6.4.1, csi-attacher v4.8.1 to v4.13.1, csi-resizer v1.13.2 to v2.3.1, csi-snapshotter
  v8.2.1 to v8.7.1, csi-node-driver-registrar v2.13.0 to v2.18.1, livenessprobe v2.15.0 to v2.20.1. Two cross a major
  (provisioner 5 to 6, resizer 1 to 2), so the chart's `kubeVersion` is now `>=1.34.0-0` (they need the
  `storage.k8s.io/v1` VolumeAttributesClass API). The controller's ClusterRole adds `update` on VolumeSnapshots and
  `update`/`patch` on VolumeGroupSnapshotContents (and their status), as the sidecars' own RBAC asks. The
  release candidates proved provisioning, attach, resize and snapshots on real clusters.

- Chart `ankra-cloud-cosi` 0.2.0: the `ankra-objects-key` BucketAccessClass is no longer created by default
  (`bucketAccessClass.enabled: false`). Every BucketAccess of it gets the account's one S3 key in its zone, which
  opens every bucket of the account there, so anyone allowed to create a BucketAccess in any namespace got all of them.
  Upgrading removes the class (BucketAccesses already granted keep their Secrets, and the driver's revoke does nothing,
  so rotate the zone's key to cut them off); set `bucketAccessClass.enabled=true` to keep it. The README says how to
  restrict who may create BucketAccesses.
- Chart `ankra-cloud-cosi` 0.2.0: the driver's Secret rule drops `list`, `watch` and `patch`; the sidecar only gets,
  creates, updates and deletes the Secret a BucketAccess names.
- Chart `ankra-cloud-csi` 0.4.0: the node plugin's livenessprobe listens on `127.0.0.1:9809` instead of every
  interface of the node (the pod uses the host network), and the kubelet probes it there (`node.healthz.port`,
  `node.healthz.bindAddress`).

### Added

- Chart `ankra-cloud-csi` 0.4.0: every sidecar has a CPU and memory request and a memory limit
  (`sidecars.<name>.resources`). With `controller.replicas` above 1, a PodDisruptionBudget (`maxUnavailable: 1`) and a
  preferred podAntiAffinity on the hostname (`controller.podDisruptionBudget.enabled`, `controller.spreadAcrossNodes`).
- Both charts: `values.schema.json` (types only; unknown keys are still accepted) and helm-unittest suites under
  `tests/`, which the packaged charts leave out.

### Added

- The COSI driver `cosi.ankra.cloud` (chart `ankra-cloud-cosi` 0.1.0, image
  `share.ankra.cloud/library/ankra-cloud-cosi:v0.1.0`) for Ankra Cloud object storage, on the COSI `v1alpha1` API
  (CRDs, controller and provisioner sidecar v0.2.2). A BucketClaim enables object storage in its BucketClass's `zone`
  and creates an S3 bucket there; a BucketAccess (`authenticationType: Key`) gets the zone's S3 key. Every access in a
  zone gets the same account key, revoking leaves the key in place, and a bucket is deleted only when it is empty.
  `deploy/cosi-controller` installs the COSI CRDs and controller with the release image pinned by digest.

## v0.3.6

Driver only, in chart 0.5.0.

### Fixed

- Driver: a new XFS volume mounts again. The drivers from v0.3.1 to v0.3.5 formatted XFS with a feature of Linux 6.13
  (`METADIR`), and a node with an older kernel refused to mount the volume; earlier ones used features of Linux 6.10.
  XFS is now formatted with the features Linux 5.15 knows, and every image build checks that. ext4 was never affected.
  **Upgrading:** an XFS volume that was created empty and never mounted stays that way and holds no data: delete its
  claim and create it again. Keep one that was restored or cloned from a volume in use: it holds the data of its source
  and mounts after the upgrade (the next entry). (ankra-6utn1y)
- Driver: an XFS volume restored from a snapshot or cloned from a volume mounts on the node where its source is
  mounted (`nouuid`). (ankra-6utn1y)
- Driver: a volume restored from a snapshot or cloned into a larger claim gets the claim's size. The disk had it, but
  the file system kept its source's size. A volume restored before the upgrade grows the next time it is mounted on a
  node. One that cannot grow, such as an ext4 file system with errors, is mounted at the size it has and the node
  plugin logs a warning. (ankra-xfjf8d)

## v0.3.5

Driver only, in chart 0.5.0-rc.3.

### Fixed

- A volume the cloud still calls attached after Kubernetes detached it is now detached and deleted.
  `DeleteVolume` refused it, nothing else ever detached it, and its PersistentVolume stayed `Released` while the delete
  was retried for good. The driver detaches it only from a node of its own cluster that reports the volume neither
  attached nor in use, and only when no second PersistentVolume names the volume; otherwise the delete is refused as
  before and the error says why. It reads PersistentVolumes, Nodes and CSINodes with the RBAC the chart already grants.

### Security

- `golang.org/x/net` and `golang.org/x/text` move to releases with the current security fixes (#24).

## v0.3.4

### Fixed

- The attaches and detaches of one server run at once again. v0.3.3 queued them, each holding the server until its
  hot-plug ended, on the premise that the API runs one operation on a server at a time; the API has run any number of
  storage attaches and detaches on one server together since 2026-11-10, and keeps only its other operations (start,
  stop, reboot, resize, ...) apart from them. On a busy CI node the calls waited in line behind slow hot-plugs and
  `ControllerPublishVolume` and `ControllerUnpublishVolume` ran out their deadline. An attach or detach refused with 409
  still waits for an operation that holds the server and is sent again, and no longer waits for another volume's
  attach or detach, which is never why the API refused it.

## v0.3.3

### Fixed

- The controller stays inside the API's per-token rate limit instead of meeting it with 429s. A busy CI cluster
  created, attached, detached and deleted a volume for nearly every pipeline step, and each wait polled its own
  operation every 2 s, each `CreateVolume` paged through every storage of the account, and each attach read its server
  again: on 2026-11-29 that passed 600 requests a minute, attaches failed with `429 Too Many Requests` for hours, and
  every refused call was retried at once. Now every request goes through one budget (80% of the limit the API reports,
  `--api-requests-per-minute` to set it), a 429 or a spent window pauses every request until the API says, and the
  refused request is sent again. One list of the account's active operations answers for every wait, concurrent
  creates share listings of the storages (at most two at a time), and a server read is reused for 5 minutes.
- `ControllerPublishVolume`, `ControllerUnpublishVolume` and `DeleteVolume` wait for an operation still working on the
  storage, and answer `UNAVAILABLE` when it cannot be watched to its end. The storage names its server as soon
  as an attach is accepted, so a retry after a timeout answered before the disk was plugged in, and the node gave up
  with `device ... did not appear within 1m0s`.
- Attaches and detaches of one server are queued, and one refused with 409 while another operation runs on the server
  waits for it and is sent again. The API runs one operation on a server at a time: a pod with three volumes made two
  of three attaches fail and wait out external-attacher's back-off, which grows to minutes.
- external-attacher runs 50 workers (`controller.attacherWorkers`) instead of 10, with 20 Kubernetes API requests a
  second: ten slow attaches no longer hold up every other attach and detach of the cluster.

## v0.3.2

### Fixed

- `CreateVolume` leaves no storage behind when provisioning fails. external-provisioner stops asking about a claim
  that was deleted once `CreateVolume` answers a code other than `CANCELLED`, `DEADLINE_EXCEEDED`, `UNAVAILABLE` or
  `ABORTED`, and no PersistentVolume exists yet, so `DeleteVolume` is never called: a storage that still exists at
  that moment is never deleted and keeps its room in the pool. The driver answered such a code (`INTERNAL`) with a
  storage in place when the create operation failed, when a storage it was waiting for turned to `error`, and when a
  call to the API got no answer or a 500 while the create went on. Now a storage that failed to provision is deleted,
  and the answer is `INTERNAL` only once it is gone; until then, and whenever the API could not be asked, the answer
  is `DEADLINE_EXCEEDED`, `ABORTED` or `UNAVAILABLE`, so external-provisioner keeps calling.
- A storage is created only by a call that finds none of the volume's name. A retry no longer creates a second
  storage beside one that is still being deleted, and a storage whose delete failed is deleted again by the next
  call. The call that cleared a failed storage away creates no replacement: the next call does, for a claim that is
  still there.
- `DeleteVolume` waits for a storage that is already being deleted. The API refuses a second delete with 409, which
  the driver answered as `FAILED_PRECONDITION` on every retry of a `DeleteVolume` whose first call had timed out.
- An API error without an HTTP status (a call that got no answer) and a 500 are answered `UNAVAILABLE`, not
  `INTERNAL`, by every controller call: the API may have carried the request out, and the sidecars take `INTERNAL` to
  mean that nothing is in progress.

## v0.3.1

### Fixed

- A `local-nvme` storage refused because the Ankra Local pool of its node is full is answered `RESOURCE_EXHAUSTED`
  again, so external-provisioner hands the claim back to the scheduler and the pod is placed on a node with room. The
  driver recognised that refusal by the wording of the API's `detail`. The API has since reworded the text for
  customers and names the refusal in a `reason` member of its problem document, so the driver answered
  `FAILED_PRECONDITION` (for the API's 409) or `UNAVAILABLE` (for its 503), and external-provisioner retried the full
  node for as long as the pod waited. The driver now reads `reason` (`not_available_in_zone` with 409,
  `capacity_unavailable` with 503) and still recognises the wording of an API that sends none. The tests send the
  API's current body through the HTTP client, and the fake API answers with it too.

## v0.3.0

### Added

- Storage capacity tracking. The controller implements `GetCapacity` and advertises `GET_CAPACITY`; the chart sets the
  CSIDriver's `storageCapacity: true` and runs external-provisioner with `--enable-capacity`, so a `CSIStorageCapacity`
  is published for every node and StorageClass, and the scheduler binds a `WaitForFirstConsumer` claim only to a node
  whose capacity fits it. The capacity is the Ankra Cloud API's own answer (`GET /v1/servers/{id}/storage-capacity`):
  for `local-nvme`, and for a class without a tier in a zone whose default is `local-nvme`, the room left in the Ankra
  Local pool of the node's compute node under the pool's used thresholds and overcommit ratio, computed by the rule
  that refuses `create_storage` with `409 the node's Ankra Local pool takes no new volumes`. Before, a claim could be
  bound to a node whose pool was full; `CreateVolume` then failed until other volumes were deleted, which held CI
  workspaces `Pending` for 15 to 19 minutes on ankra-ci-sto1 (ankra-q573dh.79.5).
- Tiers the API does not limit per node (the Ankra Storage tiers, a pool whose agent reports nothing yet, a tier the
  zone refuses everywhere) and a server the API does not know report the largest volume the API takes (4096 GiB),
  which is what the scheduler assumed before: capacity only steers the choice of node, and a claim no node can take
  still gets the API's reason from `CreateVolume`. Other API failures leave the last published capacity in place.
- One read of a server's capacity answers its StorageClasses for `--capacity-cache-ttl` (10s), so a poll costs one
  API call per node. Values `capacity.enabled` (default `true`), `capacity.pollInterval` (`30s`) and
  `capacity.cacheTTL` (`10s`); the controller gets a namespaced Role for `csistoragecapacities` and for reading its
  pod and ReplicaSet (the objects are owned by the controller Deployment).

## v0.2.3

### Fixed

- A local-nvme volume whose selected node sits on a host whose Ankra Local pool takes no new volumes now fails
  `CreateVolume` with `ResourceExhausted` instead of `FailedPrecondition`. external-provisioner then drops the
  PVC's selected node and the scheduler places the pod on a node whose host has room; before, the pod stayed
  Pending on the full node indefinitely. Other conflicts keep `FailedPrecondition` (ankra-ndm2sq).

## v0.2.2

### Fixed

- Release builds now use the digest-pinned Go 1.26.10 toolchain, including the upstream crypto/x509
  certificate verification fix in GO-2026-6809. Both Go modules require that patched minimum version.
  The driver also updates golang.org/x/net to 0.62.0, which fixes GO-2026-6860 and GO-2026-6866.
  This release retains the HTTP/2 connection health checks from 0.2.1 and changes no storage classes,
  credentials or volume configuration (ankra-t9c7w.36.16).

## v0.2.1

### Fixed

- The API client health-checks its HTTP/2 connection: a connection that stops answering is pinged after 15 seconds
  without a frame and closed when the ping goes unanswered for 10 seconds, so the next call dials a fresh one. Before,
  every call kept going onto the dead connection and waited out the 60-second timeout until the kernel reset it, minutes
  later, and workspace volumes stayed `Pending` the whole time (ankra-t9c7w.36.24).

## v0.2.0

### Fixed

- A `local-nvme` volume is created on the compute node that runs the scheduled node's server (`placement.server_id` on
  `create_storage`). Before, the API placed it on the least-loaded node and attaching it failed with `409 Conflict:
  local-nvme volumes live on one node`.

### Changed

- The default StorageClass is `ankra-default`, which names no tier: each volume gets its zone's default storage tier,
  so claims without a class work in zones without Ankra Storage (where only `local-nvme` is offered). `ankra-standard`
  stays and is no longer the default.
- A StorageClass without a `tier` parameter now means the zone's default tier, not `standard`.
- The API client is regenerated from the current Ankra Cloud OpenAPI document.

## v0.1.0

First public release.

### Added

- The CSI driver `csi.ankra.cloud`: dynamic provisioning for the `standard`, `maxiops`, `hdd` and `local-nvme` tiers,
  hot-plug attach and detach, online expansion, snapshots, restore from a snapshot and clones, in `Filesystem` and
  `Block` volume mode (ReadWriteOnce).
- Topology by zone, and by server for `local-nvme` volumes; every StorageClass binds on first consumer.
- The Helm chart `ankra-cloud-csi`, published to https://ankraio.github.io/ankra-charts and
  `oci://share.ankra.cloud/charts`, and plain manifests in `deploy/`.
- Multi-arch images (linux/amd64, linux/arm64) at `share.ankra.cloud/library/ankra-cloud-csi`, built without a daemon
  with apko and ko, with an SPDX SBOM.
