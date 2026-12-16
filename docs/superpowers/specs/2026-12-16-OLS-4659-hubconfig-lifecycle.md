# OLS-4659: HubConfig activation and lifecycle contract

The [parent fleet contract](https://github.com/openshift/ols/blob/49c26a1198efd0b74f5df1556e7f1097f709566e/.ai/spec/what/multicluster-ops.md#shared-interfaces-and-delivery-ownership-planned-ols-4659-ols-4660) is authoritative for the HubConfig wire API. This document describes the hub implementation and the handoff to OLS; it does not define the per-run cleanup evidence protocol.

## Activation and inventory

Creating the cluster-scoped singleton `HubConfig/cluster` requests activation; deleting it requests shutdown. Do not add an OLSConfig switch. Remove `HubConfig.spec.clusterRegistryMode` and `SpokeCluster.spec.credentialSource` from the public types, generated schemas and examples. MCE is the only inventory. `spec: {}` continuously discovers all eligible clusters; optional `spec.mce.selector.matchLabels` narrows ongoing discovery. Selection never bypasses the ownership and eligibility checks in [the hub spec](../../../.ai/spec/what/system-overview.md).

On a supported platform, an active object requests normal operation; an absent or terminating object never authorizes enrollment. Known unsupported platforms do not start normal runtime. Unknown support is retryable and never establishes teardown intent. Platform uncertainty is not an alternative to the explicit deletion and acknowledgement checks below. Workflow execution independently requires an unsuspended AgenticOLSConfig.

## Status contract

Enable the status subresource. Model `status.conditions` as `[]metav1.Condition`, a list-map keyed by `type`. Condition types and owners:

| Type | Writer | Meaning |
| --- | --- | --- |
| `ControllerAvailable` | OLS operator | True when the controller Deployment is available. False with startup reason while deploying. Not evidence of working discovery. |
| `DiscoveryReady` | Hub | True after prerequisites are usable and inventory has been read successfully, including zero matches. False with `ConfigurationBlocked` for missing required MCE/ACM APIs: name the API and corrective action. Report inventory errors separately and retry on the same CR; an error never establishes absence or authorizes decommissioning. |
| `FleetShutdown` | Hub | On deletion, False with `Draining` (identify blocking runs/approval waits), then `Decommissioning`; True when hub-side shutdown work is finished. Not teardown authorization by itself. |
| `RemoteCleanupIncomplete` | Hub | True when post-drain remote cleanup could not finish. Identify affected spokes and failures in logs and Warning Events before CR removal. This can coexist with completed hub-side shutdown. |

Active hub readiness means both availability and discovery readiness are true for the current configuration, not that every spoke is healthy. Absent/unobserved conditions do not mean success. Preserve spoke-specific diagnostics on SpokeCluster. Agentic supplies per-run cleanup evidence; it is not a third HubConfig status writer. Use `observedGeneration` for configuration freshness, not as a substitute for shutdown identity.

Every HubConfig status writer (including OLS availability and hub shutdown completion) must PATCH `/status` using JSON Merge Patch with `metadata.resourceVersion` from the **same snapshot used to compute the observation**. In controller-runtime: deep-copy the snapshot, change only the owned condition by type or the owned field, then call `Status().Patch` with `client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})`. Preserve all other conditions and fields, including `shutdownCompletion`; JSON Merge Patch replaces a changed array as a whole even when the schema declares a list-map. Skip unchanged writes. On conflict, discard the observation, read again and recompute for the current UID, generation and deletion state. Never replay an old observation with a new resourceVersion. Do not mix this protocol with server-side apply, unlocked patches or whole-status updates.

## Finalizer and acknowledgement

OLS alone manages `ols.openshift.io/hub-controller-cleanup` on HubConfig. Persist it before provisioning runtime; do not provision if deletion won that race. Once deletion begins, reconcile shutdown only. Keep or recreate the hub if it is needed for shutdown, including deletion during startup. Do not rely on ordering between Kubernetes finalizers or infer completion from the disappearance of `hub.openshift.io/adapter-cleanup`.

The hub alone writes optional `status.shutdownCompletion`. When present, both `uid` (the HubConfig UID) and `deletionTimestamp` (the HubConfig metadata timestamp) are required. Omit this record until the hub has **no remaining work requiring its process**, including its own finalizer obligations. On the final hub metadata/status writes, OLS's still-present finalizer holds the object. A restart between writes must allow the hub to resume and publish completion. Once published, the record must survive status updates and reconciler restarts.

The producer first gates new work and drains admitted runs through credential-consuming cleanup; terminal phase alone is insufficient and approval waits have no drain timeout. Decommission registrations and generated resources only after drain. Incomplete remote cleanup may be acknowledged after reporting; unresolved hub-side cleanup or permission failures must retry, not acknowledge. This ticket defines the record, not a shortcut that writes it before the OLS-4660/4787 producer exists.

OLS accepts the record **only on a terminating object and only if both fields match its current metadata**. Missing, stale or malformed evidence cannot authorize teardown. After acceptance, do not self-heal the Deployment: idempotently remove runtime, confirm absence, then remove only the OLS finalizer with conflict protection. Preserve static APIs/RBAC and unrelated finalizers. Do not apply an OLSConfig cleanup timeout here.

## Verification and delivery

- **OLS-4659 (hub):** regenerate DeepCopy and CRDs; update examples and validate omitted/filtered selector round trips and absence of both retired fields. Verify actionable blocked-to-ready recovery on the same UID, healthy empty inventory, failed reads without removal, and discovery readiness independent of spoke health. Exercise concurrent status writes against the API server: condition entries and the completion record survive another writer's update.
- **Shared contract tests:** cover absent/active/terminating intent across supported/unsupported/unknown platforms and independent workflow opt-in. For completion validation cover missing evidence, previous UID, mismatched deletion time, matching evidence on an active CR, and a matching terminating CR. Unknown platform alone must never authorize runtime removal.
- **OLS-4660/4787 (coordination and completion), OLS-4661 (OLS runtime):** exercise deletion during startup, blocked runs, hub restart before acknowledgement, OLS restart after acknowledgement but before runtime deletion, and restart after runtime deletion but before finalizer release. Assert no enrollment during shutdown, no teardown before acknowledgement, no runtime recreation after acknowledgement, and no finalizer release while owned runtime remains. These execution tests belong with their producers/consumers, not a simulated claim of end-to-end coverage by the hub API PR.
- Align the reviewed contract through OLS-4432 and hand the generated hub CRD revision to OLS-4430 for bundle sync. Backend/fixture removal remains OLS-5023. No runtime reconciliation or shutdown execution is introduced by this design document.
