# End-to-End Testing

This file covers both the **automated** multicluster e2e suite (T1 kind / T2 OCP) and the legacy manual test.

---

## MCE discovery E2E

Use a test hub with lightspeed-hub and MCE installed, an active `HubConfig/cluster`, and an eligible ManagedCluster. The suite waits for the discovered registration and verifies ownership and presence of its generated standing and adapter credentials. It does not import administrator-supplied registration Secrets.

```sh
MC_HUB_KUBECONFIG=/path/to/hub.kubeconfig MC_SPOKE_NAME=spoke-east make mc-product-e2e
```

The previous kind fixture does not supply an MCE inventory and is retired.

## Alert Pipeline E2E Suite (OLS-4478)

Validates the full hub-managed alert pipeline on real OpenShift clusters: a spoke
PrometheusRule fires, the hub multicluster alerts-adapter polls the spoke AlertManager and
creates an AgenticRun on the hub, and the agentic stages (Analysis, Execution, Verification)
fix the fault on the spoke. Design: `.ai/spec/what/multicluster-testing.md`, section
"Alert pipeline E2E".

Build tag: `alert_pipeline_e2e`. Runs only on dedicated, ephemeral, connected OCP test
clusters (it raises a `severity: critical` alert on the spoke).

### Cluster setup script

`hack/alert-pipeline-setup.sh` (`make alert-pipeline-setup`) prepares a fresh OpenShift 5 cluster
as hub and spoke, with ACM as the inventory, and satisfies every prerequisite below. It is
idempotent; re-running converges.

```bash
export KUBECONFIG=/path/to/cluster-admin.kubeconfig   # static token or client certificate
export HUB_IMAGE=<lightspeed-hub image>               # e.g. the Konflux image of the PR
export OPENAI_API_KEY=<key>                           # or SKIP_LLM_SETUP=true
make alert-pipeline-setup
```

Steps: install ACM (hub self-management off, `availabilityConfig: Basic`, and the ACM components the
test does not use turned off: `multicluster-observability`, `search`, `grc`, `insights`,
`submariner-addon`, `volsync`, `console`, `app-lifecycle`; override with `ACM_AVAILABILITY` /
`ACM_DISABLED_COMPONENTS`), import
the hub as ManagedCluster `hub-self`, deploy lightspeed-agentic-operator (manifests from
`AGENTIC_OPERATOR_REF`, default `main`) and the hub, create `HubConfig` in `mce` mode and wait
for `SpokeCluster/hub-self`, configure `LLMProvider`/`Agent/default` (`LLM_MODEL`, default
`gpt-6.1-sol`) and an all-`Automatic` `ApprovalPolicy`, silence any firing critical alerts, then
enable and restart the alerts adapter.

Pre-existing critical alerts are silenced for `SILENCE_DURATION_HOURS` (default 24) through an
`oc port-forward` to AlertManager and listed in the script output; the test's own alert is never
silenced. Required tools: `oc`, `curl`, `git`, `make`, `go`. Image overrides:
`AGENTIC_OPERATOR_IMAGE`, `SANDBOX_IMAGE`, `ALERTS_ADAPTER_IMAGE` (default: Konflux `:main`).

### Konflux CI

`.tekton/integration-tests/pipelines/alert-pipeline-e2e-pipeline.yaml` runs the setup script and the
test for a `lightspeed-hub` snapshot: it provisions an AWS HyperShift OpenShift 5 cluster
(`openshift-version-prefix`, default `5.0`), checks out the snapshot commit, runs
`make alert-pipeline-setup` with the snapshot image and the tenant `openai` Secret, then
`make alert-pipeline-e2e`, and pushes logs and cluster resources to
`quay.io/openshift-lightspeed/ols-operator-artifacts`. The IntegrationTestScenario is maintained
outside this repository.

### Prerequisites

The suite verifies these in `BeforeSuite` and fails with a hint when one is missing:

1. HubConfig exists and `SpokeCluster/$MC_SPOKE_NAME` has `Connected`, `Provisioned` and
   `AdaptersReady` all `True`.
2. The adapter allows the `Critical` receiver and has no pre-run delay. The hub creates
   `hub-alerts-adapter-config` with an empty allowlist and never overwrites it:

   ```bash
   oc -n openshift-lightspeed edit configmap hub-alerts-adapter-config
   # config.yaml:
   #   filtering:
   #     allowedReceivers: [Critical]
   ```

3. The adapter pod started after the spoke became `AdaptersReady` and after the last
   ConfigMap change (config is read only at startup):

   ```bash
   oc -n openshift-lightspeed rollout restart deploy/lightspeed-hub-alerts-adapter
   oc -n openshift-lightspeed rollout status deploy/lightspeed-hub-alerts-adapter
   ```

4. The spoke uses default OpenShift monitoring (`severity=critical` routes to `Critical`).
5. lightspeed-agentic-operator is installed on the hub; `AgenticOLSConfig/cluster`, if
   present, is not suspended.
6. `ApprovalPolicy/cluster` sets every stage to `Automatic`. The suite creates it that way
   when absent and fails if an existing policy has any other mode.
7. Unless `SKIP_LLM_STAGES=true`: `Agent/default` exists with a model and an existing
   `LLMProvider`.

### Run

```bash
export MC_HUB_KUBECONFIG=/path/to/hub.kubeconfig
export MC_SPOKE_KUBECONFIG=/path/to/spoke.kubeconfig
export MC_SPOKE_NAME=<SpokeCluster name for that spoke>

SKIP_LLM_STAGES=true make alert-pipeline-e2e   # Phase 1 only, no LLM needed (~7m)
make alert-pipeline-e2e                        # full pipeline with a real provider (~11m)
```

For a single cluster acting as hub and spoke, point both kubeconfig variables at the same
file:


- **ACM / MCE mode:** discovery always skips the hub's self-import (`local-cluster`). Disable
  self-management and import the hub again under another name (validated on OCP 5.0.2 with
  ACM 5.0; test clusters only):

  ```bash
  oc -n open-cluster-management patch multiclusterhub multiclusterhub --type merge \
    -p '{"spec":{"disableHubSelfManagement":true}}'      # ACM removes local-cluster
  oc create ns hub-self
  oc apply -f - <<'YAML'
  apiVersion: cluster.open-cluster-management.io/v1
  kind: ManagedCluster
  metadata: {name: hub-self, labels: {cloud: auto-detect, vendor: auto-detect}}
  spec: {hubAcceptsClient: true}
  YAML
  oc -n hub-self create secret generic auto-import-secret \
    --from-literal=autoImportRetry=5 --from-file=kubeconfig=$KUBECONFIG
  # HubConfig: spec: {}  -> SpokeCluster/hub-self is discovered
  export MC_SPOKE_NAME=hub-self
  ```

> **Caution:** with `ApprovalPolicy/cluster` fully `Automatic`, *any* real critical alert on
> the spoke gets an auto-approved remediation run. Silence unrelated critical alerts on test
> clusters (`amtool silence add alertname=<name>`).

### What it does

| Step | Detail |
|---|---|
| Fixture | Namespace `ls-alert-e2e-<id>` (labelled `openshift.io/cluster-monitoring=true`), Deployment `e2e-app` mounting missing ConfigMap `e2e-app-config`, PrometheusRule `LightspeedE2EDeploymentUnavailable` (critical, `for: 1m`) |
| Phase 1 (5m) | Exactly one AgenticRun appears with `spec.targetCluster`, spoke label `spoke-<name>`, alert labels, `proof=<id>` in `spec.request`, agent `default` |
| Phase 2 (10m per stage) | `Analyzed`, `Executed`, `Verified` become `True`; ConfigMap has `proof=<id>`; Deployment Available with unchanged generation |
| Cleanup (up to ~9m) | Fix the fault if still present, wait until the alert clears (4m after the Deployment became Available), delete the fixture AgenticRuns (finalizers never stripped), then the spoke namespace |

On failure, the AgenticRun status, its Analysis/Execution/Verification results and the spoke
namespace events are printed.
