# Deployment RBAC and hostpath e2e

## One shared RBAC manifest

[`rbac.yaml`](rbac.yaml) is the only maintained RBAC manifest for the AIO
sidecars. Users and the hostpath e2e deployment apply this same file:

```bash
kubectl apply -f deploy/rbac.yaml
```

It contains five resources:

- ServiceAccount `csi-sidecars` in `default`.
- ClusterRole `csi-sidecars-runner` and its ClusterRoleBinding.
- Role `csi-sidecars-cfg` in `default` and its RoleBinding.

Configure the driver workload with `serviceAccountName: csi-sidecars`. The
manifest installs permissions only, not a CSI driver or controller Deployment.
It combines the existing attacher, provisioner, resizer, snapshotter, and
health-monitor permissions. Leadership leases, CSIStorageCapacity publishing,
and ReplicaSet owner lookup remain namespace-scoped. It does not grant Secret
or ReferenceGrant access; add narrowly scoped permissions if required by your
driver or enabled features.

For another namespace, update the ServiceAccount, Role and RoleBinding
`metadata.namespace`, all binding subjects' `namespace`, and the workload
namespace consistently. Passing `kubectl -n` alone does not override explicit
namespaces in this file. Use distinct resource names/bindings when deploying
independent CSI installations into the same cluster.

### Manual maintenance

When updating upstream controller code, enabled features, or the health-monitor
image, review the permission changes and edit **only `deploy/rbac.yaml`**. Do not
retain per-controller upstream RBAC copies or a separate e2e variant. Neither
`sync.sh` nor deployment regenerates, downloads, or selects RBAC by version or
image tag. The previous `CSI_*_RBAC` and `UPDATE_RBAC_RULES` settings are unused.

The hostpath script references this file directly; its workload YAML does not
contain another ServiceAccount or RBAC bindings. Changes therefore take effect
for both user deployments and e2e without synchronization between copies.

### Upgrading an existing deployment

Apply the shared RBAC before rolling the workload to ServiceAccount
`csi-sidecars`. `kubectl apply` does **not** delete resources from older
manifests. After confirming that no workloads use the old per-controller
accounts or `csi-hostpathplugin-sa`, manually remove their obsolete bindings,
roles, and accounts as appropriate. Do not delete roles that other CSI
installations still use, or remove the shared RBAC while workloads reference it.

## Kubernetes 1.31 hostpath test deployment

`kubernetes-1.31/` is the legacy fixture selected by `.prow.sh`.
`release-tools/prow.sh` discovers its `deploy.sh`, loads the commands declared
by the root `Makefile`, and invokes it before running the storage tests.

The script applies `deploy/rbac.yaml`, rewrites configurable upstream image
references, deploys the hostpath manifests, retargets the snapshot-controller to
the locally built image, and waits for each StatefulSet rollout with a
five-minute timeout. An empty StatefulSet selection is an error. Failures retain
workload, shared-RBAC, and pod-log diagnostics. When `CSI_PROW_TEST_DRIVER` is set,
it writes the storage test configuration there and pins `ClientNodeName` to the
node hosting the driver.

| File under `kubernetes-1.31/` | Contents |
| --- | --- |
| `hostpath/csi-hostpath-driverinfo.yaml` | The `CSIDriver` object for `hostpath.csi.k8s.io`. |
| `hostpath/csi-hostpath-plugin.yaml` | Single-replica hostpath StatefulSet using the shared `csi-sidecars` ServiceAccount. |
| `hostpath/csi-hostpath-snapshotclass.yaml` | The `VolumeSnapshotClass` selected by the tests. |
| `hostpath/csi-hostpath-testing.yaml` | Test-only `socat` StatefulSet and NodePort service exposing `csi.sock`. Do not install in production. |
| `test-driver.yaml` | Storage-test capabilities copied to `CSI_PROW_TEST_DRIVER`. |

The plugin StatefulSet runs the hostpath driver, node-driver-registrar,
livenessprobe, health monitor, and one `csi-sidecars` container running all four
AIO controllers. Upstream images can be redirected using the registry/tag
variables documented in `deploy.sh`; these overrides do not change RBAC.

The cluster-wide snapshot-controller is separate from the AIO sidecars and this
shared RBAC. `.prow.sh` installs its CRDs, RBAC, and Deployment from the
committed `pkg/snapshotter/` snapshot, using the locally built
`snapshot-controller:csiprow` image. When the Deployment exists, `deploy.sh`
confirms that image and waits for its rollout before the e2e tests.

The versioned hostpath manifests are an e2e fixture, not a production deployment.

In the Prow test cluster, the deployment first starts the four standalone
sidecars from the original hostpath fixture and waits for them to hold their
Leases. It then scales the StatefulSet to zero, waits for the old Pod to be
deleted, and deploys AIO. Before CSI sanity and storage E2E begin, the script
checks that the AIO leader took over each original Lease and still holds it.

### Migrating from individual controller sidecars

To roll a Deployment from individual sidecars to AIO, enable `--leader-election`
and point the AIO readiness probe at `/healthz/leader-election` on the configured
`--http-endpoint`. After all selected controllers finish their ordinary
initialization, a standby passes the probe while it waits for leadership. This
allows a Deployment with `maxUnavailable: 0` and positive `maxSurge` to retire
the old holders ([issue #10](https://github.com/kubernetes-csi/kubernetes-csi/issues/10)).

The unified Lease is named `csi-sidecars-<driver>` in the leader-election
namespace, with the driver name sanitized as in the individual sidecars.

All AIO replicas for the same driver and leader-election namespace share that
Lease and must use the same `--controllers` set. Only the elected replica runs
its selected controllers. To run separate controller groups for the same
driver, give each group a different `--leader-election-namespace` and grant its
ServiceAccount Lease access there. If the legacy Leases live in another
namespace, set `--legacy-lease-overrides` as described below.

By default (`--legacy-lease-election=true`), after winning the AIO Lease,
the leader contends for all selected standalone Leases in parallel. It starts
workers only after acquiring all of them and keeps renewing them to prevent
a surviving standalone standby from resuming the same work. Each new AIO
leader does this even if an earlier version annotated the migration as completed.

Each Lease API request times out after half of `--leader-election-renew-deadline`
(5 seconds by default). AIO retries transient acquisition errors while waiting
for the current holder to step down.

On SIGTERM, AIO drains its workers, stops renewing Leases, and makes one
release attempt for each Lease it still holds. If a release fails, AIO reports
the error and exits. The remaining Lease expires normally. Set
`--feature-gates=ReleaseLeaderElectionOnExit=false` to rely on expiry alone.

The default old Lease names are `external-attacher-leader-<driver>`, `<driver>`,
`external-resizer-<driver>`, and `external-snapshotter-leader-<driver>` for
attacher, provisioner, resizer, and snapshotter respectively. The driver name
is sanitized as in each individual sidecar. All default to the AIO
leader-election namespace. Check the actual names and namespaces in the old
deployment; for differences, pass overrides such as
`--legacy-lease-overrides=attacher=storage/old-attacher,resizer=storage/old-resizer`.
Grant the AIO ServiceAccount Lease access in every overridden namespace.

For an AIO-only installation, set `--legacy-lease-election=false` with
`--leader-election` to use only the unified Lease. After a migration, make
this change in a separate rollout once all standalone replicas have stopped
and cannot be recreated. AIO skips standalone Lease reads, acquisition, and
renewal and ignores `--legacy-lease-overrides`. Existing Lease objects can
remain after their last holder stops renewing.

Before rolling back to standalone sidecars, restore `--legacy-lease-election=true`
on every AIO replica and wait for that rollout to finish. Verify that the AIO
leader holds and renews all selected standalone Leases before starting any
standalone replicas. Use the same Lease names and namespaces in both modes.
The standalone contenders can take over as the AIO leader stops renewing.
Older AIO versions that released standalone Leases while processing require
all standalone replicas to be stopped before starting that version.

### Running the tests locally

```bash
python3 -B -m unittest discover -s tools/scripts -p 'deploy_test.py'
```

The `(block volmode)` and `(allowExpansion)` e2e patterns need loop devices,
because the hostpath driver backs those volumes with `losetup`. Under Podman
that requires a rootful machine whose `loop` module was loaded with `max_loop`
greater than zero; a rootless node container cannot create `/dev/loopN` nodes.
