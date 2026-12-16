# System Overview

The Lightspeed Hub is a Kubernetes operator that runs on a central hub cluster and manages a fleet of spoke clusters for OpenShift Lightspeed multicluster operations. It coordinates fleet-wide agentic workflows through a single control plane, brokering credentials to spoke clusters and orchestrating standalone adapters on the hub.

## Behavioral Rules

### System Role

1. The hub operator is a single Go binary (controller-runtime) running on a designated hub cluster.
2. Spoke clusters are represented by `SpokeCluster` CRs (cluster-scoped, `hub.openshift.io/v1alpha1`).
3. The hub is both control plane and compute plane (hub-managed mode). Sandboxes run on the hub, targeting spoke clusters via remote kube-api.
4. The hub does NOT reimplement the agentic engine. AgenticRun reconciliation, sandbox lifecycle, and approval enforcement stay in the agentic-operator. The hub adds the "which cluster" dimension.
5. [PLANNED] Spoke-local mode: hub is control plane only, full agentic stack deployed to spoke. See `multicluster-ops.md` in parent spec.

### Controllers

6. **SpokeCluster Controller** — reconciles SpokeCluster CRs. Validates spoke connectivity, deploys standalone adapter pods on hub, manages credential lifecycle, updates status conditions. [PLANNED: OLS-4152] The reconciler becomes purely event-driven (no `RequeueAfter`), triggered by spec changes, HubConfig changes, and `Connected` status changes from the health handler.
6a. [PLANNED: OLS-4152] **Spoke Health Handler** — a `manager.RunnableFunc` that runs independently of the reconciler on a configurable interval (CLI flag `--health-check-interval`, default 5 min). Probes each managed spoke's kube-api via `discovery.ServerVersion()` using the standing kubeconfig and patches the `Connected` status condition on change. Status changes trigger the SpokeCluster reconciler via the watch.
7. **Credential broker** — [EA target: OLS-4637, OLS-5023] Obtain credentials via MCE for an eligible, discovery-owned spoke. Generated standing and adapter kubeconfigs are outputs, never registration inputs.
8. **Adapter Orchestrator** — provisions per-spoke adapter credential Secrets on the hub and labels SpokeCluster CRs for adapter discovery. For each adapter type, creates a spoke-side SA with minimum RBAC, obtains a token, discovers the spoke's event-source endpoint, and stores everything in a credential Secret (`spoke-{adapter-type}-credential-{spoke-name}`). Adapters watch SpokeCluster CRs to discover spokes dynamically — no per-spoke adapter Deployments. The alerts-adapter is the first implementation — see `alerts-adapter-multicluster.md` in the parent spec.
8a. **Adapter Deployment Manager** — the HubConfig controller creates and manages a dedicated multicluster alerts-adapter Deployment (`lightspeed-hub-alerts-adapter`) on the hub, separate from the local single-cluster alerts-adapter deployed by lightspeed-operator. Resources: SA, RBAC, ConfigMap (`hub-alerts-adapter-config`), Deployment. [PLANNED: OLS-4787] The adapter is active only for an accepted, non-terminating HubConfig; deletion suppresses new polling/work before drain and removes runtime only in the coordinated shutdown order. The adapter image is configured via the `--alerts-adapter-image` CLI flag on the hub operator.
8b. **Hub-managed adapter egress exception**: The multicluster adapter uses the hub Kubernetes API to discover spokes and connects to their AlertManager Routes using credential Secrets provisioned as spokes register; its `ALERTMANAGER_URL` is empty so it does not poll the hub's local AlertManager. [PLANNED: OLS-4171] The hub MUST NOT introduce a hub-managed egress NetworkPolicy for this adapter under the current design. Spoke Route hostnames and potentially ports vary as spokes register; standard NetworkPolicy cannot allow-list destinations by hostname, and a fixed pod-level allow-list would disrupt supported spokes. This is deliberate non-coverage, not proof of HPSTRAT-104 compliance or a guarantee of unrestricted connectivity if cluster-admin policies apply. The local, operator-managed single-cluster adapter has a separate, restricted-egress policy plan; do not apply that plan to this deployment. Tightening hub-adapter egress requires a separately approved variable-destination strategy and tests against supported spokes. See the [parent operand-network-policies contract](https://github.com/openshift/ols/pull/104).

### Spoke Onboarding

9. When a SpokeCluster CR is created, the hub MUST validate spoke connectivity via the credential broker before marking the spoke as ready.
10. Spoke onboarding MUST be idempotent — re-applying a SpokeCluster CR must converge without side effects.
11. The hub MUST provision per-spoke credential Secrets for standalone adapters and label the SpokeCluster CR for adapter discovery.

### Spoke Health Monitoring

12. The hub MUST continuously monitor spoke health (API server reachability via the credential broker). [PLANNED: OLS-4152] Monitoring is performed by a dedicated health handler, not the reconciler's periodic requeue.
13. Spoke health status MUST be reflected in SpokeCluster status conditions (`Connected`, `AdaptersReady`).
14. A spoke transitioning to unhealthy MUST NOT block operations on other spokes.

### Dependencies

15. The agentic-operator MUST be installed on the hub cluster — it reconciles AgenticRuns with `spec.targetCluster` set.
16. The lightspeed-operator MUST be installed on the hub cluster — it provides OLSConfig, lightspeed-service, and LLM provider configuration.
17. MCE is required for spoke discovery, not for creating HubConfig.

### Deployment

18. [PLANNED: OLS-4661, OLS-4784] The unified OLS bundle installs hub APIs/static ServiceAccount/RBAC but no hub Deployment. Creating HubConfig `cluster` activates an OLS-operator-managed hub operand; there is no OLSConfig activation field or third CSV Deployment. Static permissions have sole OLM ownership and survive fleet disablement. OCP 5.0+ is a runtime boundary, not a separate bundle; HubConfig does not bypass platform gating or independent unsuspended AgenticOLSConfig workflow opt-in. Unknown platform state is not unsupported or cleanup intent.
19. All hub operator workloads run in the `openshift-lightspeed` namespace.

## CRD: HubConfig

API group: `hub.openshift.io/v1alpha1`. Cluster-scoped singleton.

**Activation API [OLS-4659].** Create `HubConfig/cluster` with `spec: {}` for ongoing discovery of all eligible clusters. To narrow discovery:
```yaml
apiVersion: hub.openshift.io/v1alpha1
kind: HubConfig
metadata:
  name: cluster
spec:
  mce:
    selector:
      matchLabels:
        lightspeed-enabled: "true"
```

### Spec Fields

| Field | Required | Description |
|---|---|---|
| `agentRBAC.defaultClusterRoles` | No | Existing spoke reader ClusterRoles. Omitted: cluster-reader and cluster-monitoring-view; explicit list replaces defaults; empty list means none. |
| `mce.selector.matchLabels` | No | Restricts ongoing discovery to matching eligible ManagedClusters, including future matches. |

### Validation

20. CRD validation MUST require `metadata.name` equals `cluster` (singleton pattern, same as ApprovalPolicy and AgenticOLSConfig).
21. The EA schema has no `spec.clusterRegistryMode` or default mode. Creating HubConfig requests discovery, not workflow authorization.
21a. Agent RBAC lists require valid nonempty ClusterRole object names. Fleet omission and explicit emptiness MUST remain distinct. Validate current effective role rules: only get/list/watch, no core Secret/RBAC access, and no wildcard bypasses. Under parent ADR 0048, only the case-sensitive ClusterRole names `cluster-reader` and `cluster-monitoring-view` bypass permission-content validation, even after administrator edits or aggregation changes. Custom fleet defaults are not exempt. Read all roles for existence/accessibility; missing roles, unsafe non-exempt roles, and API failures remain provisioning errors. Referenced role definitions and standing privileges are not managed by this feature. Exempt permissions apply in every remote phase independently of execution approval; local validation remains unchanged. See `spoke-lifecycle.md` rules 5–6 and 10.

### HubConfig Lifecycle

22. When no HubConfig exists, the hub operator MUST ignore all SpokeCluster CRs. No provisioning, no connectivity checks, no standing kubeconfigs. SpokeCluster CRs MAY exist but are not managed.
23. Accept HubConfig before ACM/MCE is ready. Report the missing prerequisite as configuration blocked and retry automatically without requiring re-creation. A successful inventory with zero eligible matches is healthy. A failed or unauthorized read is unknown inventory, not confirmed removal.
24. [PLANNED: OLS-4660, OLS-4787] HubConfig deletion gates new fleet activity, drains admitted workflows and credential-consuming cleanup, then decommissions all registrations including staged ones. Delete registrations/generated credentials, not unrelated administrator Secrets, installation-owned APIs/permissions or workflow history. After fresh completion acknowledgement the OLS operator removes runtime and releases lifecycle protection. No automatic cancellation or deadline may abandon active/approval-waiting work. MCE auto-discovered SpokeCluster CRs (labeled `hub.openshift.io/managed-by: mce-auto-discovery`) are deleted by the discovery controller along with their ManagedServiceAccount and ManifestWork companions.
25. Confirmed selector exclusion, confirmed ManagedCluster removal and explicit SpokeCluster deletion gate and drain only the affected spoke before cleanup. Never delete the ACM ManagedCluster. If eligibility persists or returns, rediscover only after the prior cleanup finishes.
26. A HubConfig create, update, or delete MUST trigger reconciliation of all SpokeCluster CRs.

### Discovery and credential eligibility [EA target: OLS-4637, OLS-4659]

27. With an active, non-terminating HubConfig, continuously discover current and future eligible ManagedClusters. Installation alone does not authorize discovery.
28. Exclude terminating clusters and the hub self-import (`local-cluster=true`), regardless of selector.
29. Create a same-name SpokeCluster and derive its API endpoint from the eligible ManagedCluster. Reconcile discovery-owned identity without overwriting permitted administrator settings such as per-spoke reader roles.
30. Before obtaining credentials or provisioning a spoke, both discovery and spoke reconciliation must use the same eligibility criteria: discovery ownership and a corresponding same-name, non-terminating, non-self-import ManagedCluster matching the current selector. Neither the ownership label nor a caller-supplied endpoint authorizes a credential read. On confirmed loss of eligibility follow rule 25; retain access needed by admitted work through cleanup. Inventory errors do not authorize decommissioning.
31. Never adopt a manual registration. If it blocks an eligible cluster of the same name, report an actionable conflict on the registration and via HubConfig status or an Event, not just logs. Explain that deleting the conflicting registration lets discovery retry.
32. `hub.openshift.io/managed-by: mce-auto-discovery` marks discovery ownership, not credential authorization. Enforce eligibility in controllers, not an admission webhook. Only the hub ServiceAccount and cluster-admins may write registrations; shipped user roles grant read-only access, with no write grants aggregated into edit/admin.

## CRD: SpokeCluster

API group: `hub.openshift.io/v1alpha1`. Cluster-scoped, one per spoke.

**Discovery-created registration (not an administrator onboarding manifest):**
```yaml
apiVersion: hub.openshift.io/v1alpha1
kind: SpokeCluster
metadata:
  name: prod-rosa-east
  labels:
    hub.openshift.io/managed-by: mce-auto-discovery
spec:
  apiServer: "https://api.prod-rosa-east.example.com:6443"
  # No credential-source choice: discovery resolves the same-name ManagedCluster.
status:
  conditions:
    - type: Connected
      status: "True"
    - type: AdaptersReady
      status: "True"
```

### Spec Fields

| Field | Required | Description |
|---|---|---|
| `agentRBAC.additionalClusterRoles` | No | Existing spoke reader ClusterRoles added to fleet defaults; duplicates are deduplicated and MCE discovery preserves additions. |
| `apiServer` | Yes | Endpoint derived from the eligible ManagedCluster, not an independent credential selector. |

### Status Conditions

| Condition | Meaning |
|---|---|
| `Connected` | Hub can reach spoke kube-api via the credential source |
| `Provisioned` | Spoke-side resources (namespace, SA, ClusterRoleBindings) are created |
| `AdaptersReady` | Per-spoke adapter credential Secrets are provisioned and adapters can reach the spoke's event sources |

### Planned Status Conditions

| Condition | Meaning |
|---|---|
| `CRDInstalled` | AgenticRun CRD installed on spoke for embedded adapters |
| `WatcherActive` | Dedicated watcher running for spoke AgenticRun CRs |
| `AgenticStackReady` | Spoke-local mode: full agentic stack deployed to spoke |

### HubConfig lifecycle status ownership [partially implemented: OLS-4659, OLS-4660]

The hub API exposes a status subresource with conditions keyed by type. For an active HubConfig, discovery reports `DiscoveryReady`; missing ManagedCluster, MultiClusterEngine, ManagedServiceAccount or ManifestWork APIs produce `ConfigurationBlocked` and automatic retry on the same CR. Discovery does not initiate fleet shutdown cleanup when HubConfig is absent or terminating. The optional `status.shutdownCompletion` record contains `uid` and `deletionTimestamp`; the API helper validates both against a terminating object. The hub does not yet produce completion evidence or implement the drain protocol. The OLS-owned `ols.openshift.io/hub-controller-cleanup` finalizer is a consumer contract, not a finalizer installed by the hub. See the [OLS-4659 design](../../../docs/superpowers/specs/2026-12-16-OLS-4659-hubconfig-lifecycle.md) for the planned writers and shutdown sequence.

Distinguish starting, configuration blocked, ready, draining, decommissioning and incomplete cleanup. The OLS operator owns controller availability; hub owns configuration/fleet/drain/decommission progress; Agentic operator owns workflow/cleanup evidence. All HubConfig status writers use a resourceVersion-locked JSON Merge Patch on `/status` from the observed snapshot, preserving unowned conditions and fields. On conflict, reread and recompute rather than replaying the old observation. The [parent fleet contract](https://github.com/openshift/ols/blob/49c26a1198efd0b74f5df1556e7f1097f709566e/.ai/spec/what/multicluster-ops.md#shared-interfaces-and-delivery-ownership-planned-ols-4659-ols-4660) defines the four HubConfig condition types, fleet acknowledgement and OLS finalizer. OLS-4660 S0 owns the separate run admission and per-run cleanup evidence protocol. Ready means controller operational and configuration accepted, not all spokes healthy; zero spokes is valid. Report approval/run blockers and incomplete remote cleanup before CR removal. Logs/Warning Events have retention limits, not a durable report API. Re-enable requires a fresh HubConfig and new registration/discovery; GitOps must stop reapplying deleted objects. Prerequisite deletion (OLS-4782) is deferred, outside this phase.

## What the Hub Operator Does NOT Do

- LLM provider configuration (stays in OLSConfig)
- AgenticRun reconciliation (stays in agentic-operator)
- Sandbox management (stays in agentic-operator)
- MCP server definitions (stays in OLSConfig)
- Approval policy enforcement (stays in agentic-operator)

## Planned Changes

| Ticket | Summary |
|---|---|
| OLS-2984 | Initial implementation — hub operator MVP |
| OLS-4152 | Lightweight spoke health check with separate time handler — rules 6, 6a, 12 |
| OLS-4171 | Retain the documented hub-managed multicluster adapter egress exception; no hub-managed adapter NetworkPolicy is introduced — rule 8b |
