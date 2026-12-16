# OLS-4659 HubConfig lifecycle implementation plan

> For agentic workers: use subagent-driven-development or executing-plans; track each step below.

**Goal:** Ship the mode-free discovery API and hub-side lifecycle status without claiming shutdown has completed before a drain producer exists.

**Architecture:** lightspeed-hub owns the CRDs and discovery reporter. OLS owns availability and runtime finalization. Keep completion identity validation in the versioned API package so consumer tests can use the same contract; do not put platform detection in the hub.

**Tech stack:** Go, kubebuilder, controller-runtime, envtest, Kubernetes status subresource.

**Spec:** [Approved lifecycle design](../specs/2026-12-16-OLS-4659-hubconfig-lifecycle.md).

## Global constraints

- Singleton `HubConfig/cluster`; no OLSConfig switch. Reconcile idempotently, create then handle AlreadyExists. Never adopt an unowned registration.
- Unknown platform state and inventory errors are not deletion signals. Workflows independently require an unsuspended AgenticOLSConfig.
- `ols.openshift.io/hub-controller-cleanup` is OLS-owned. No hub code adds/releases it; no hub API-only change emits actual shutdown completion. Do not touch unmanaged local files or credentials.
- Work on a feature branch. Use `make test`, not `go test`. Keep commits independently buildable; squash before pushing to a fork.

## Review focus

1. Same-name HubConfig recreated while a status patch retries: old status must not migrate to a new UID.
2. A stale writer racing another condition writer must preserve both conditions and completion evidence.
3. A successful empty inventory must not mask a missing API used only when there are spokes.
4. A labelled but ineligible registration must never trigger credential reads.
5. Deletion during startup must not trigger eager companion cleanup or acknowledgement.

## Task 1 — Versioned status contract

Files: `api/v1alpha1/hubconfig_types.go`, new `api/v1alpha1/hubconfig_status_test.go`, `internal/controller/crd_validation_test.go`, generated DeepCopy/CRDs.

- [ ] Add failing API-server tests for `/status`, condition list-map key `type`, and optional `shutdownCompletion` requiring both `uid` and `deletionTimestamp` when present. Table-test `(*HubConfig).HasCurrentShutdownCompletion() bool`: absent evidence, active object, old UID, and mismatched timestamp are false; terminating matching identity/time is true. Run `make test` and verify the targeted failures.
- [ ] Add the status subresource marker, typed record (`types.UID`, `metav1.Time`), identity helper, and condition constants `ControllerAvailable`, `DiscoveryReady`, `FleetShutdown`, `RemoteCleanupIncomplete`. Round-trip representative startup, blocked, ready, draining, decommissioning, incomplete-cleanup states without implying OLS or shutdown producers have shipped.
- [ ] Run `make generate manifests` then `make test`; commit the status contract and generated artifacts.

## Task 2 — Remove mode/source fields without granting new credential access

Files: `api/v1alpha1/{hubconfig,spokecluster}_types.go`, `internal/controller/{mce_discovery,spokecluster}_controller.go`, `internal/credential/{broker,mce,secret}.go`, `cmd/main.go`, affected API/controller/credential tests and generated files. Coordinate with OLS-5023 before editing: use its merged runtime changes if available. If not, bring forward only compile-required adaptations; leave wholesale backend and fixture retirement there. Do not retain a hidden API field or invent a Secret fallback to preserve old tests.

- [ ] Add failing CRD/schema and reconciliation tests: neither property exists; `spec: {}` and `mce.selector.matchLabels` round-trip; a later matching ManagedCluster is discovered. Assert no calls to the credential reader for unowned, absent, terminating, self-import or selector-mismatched ManagedClusters, or an inventory read error. Run `make test` to establish failures.
- [ ] Remove both public fields, schema rules and branches that rely on their values. Use the same eligibility check in discovery and spoke reconciliation before provisioning. Wire the MCE reader to verified same-name identity, not user-supplied endpoints or a label alone. Preserve administrator settings; existing unowned collisions get actionable diagnostics, not adoption. If coordinated runtime changes cannot be separated into a buildable commit, sequence the two tickets together rather than shipping an unsafe intermediate state.
- [ ] Update affected Go callers/tests, run `make generate manifests`, `make build` and `make test`; commit the mode-free migration.

## Task 3 — Report discovery status safely and recover on the same object

Files: `internal/controller/mce_discovery_controller{,_test}.go`, new `internal/controller/hubconfig_status{,_test}.go`, `internal/controller/suite_test.go`, `config/rbac/role.yaml` if generated permissions change.

- [ ] Add failing tests for absent/terminating gates; missing ManagedCluster, ManagedServiceAccount or ManifestWork API even with zero inventory; blocked → ready after installation on the same UID; healthy empty results; and transient/forbidden list failures with existing registrations/credentials intact. Include startup deletion before a first successful list. Verify with `make test`.
- [ ] Probe the required API resources before claiming readiness. Distinguish missing API (`ConfigurationBlocked`, name the resource and corrective action) from inventory read failure; retry both without spec edits. Set `DiscoveryReady=True` after configuration and inventory are accepted, independently of individual spoke health. Avoid hot loops: do not patch unchanged conditions. Do not call eager discovery cleanup on absent/terminating gates; defer actual drain/decommission to its producer.
- [ ] Implement a condition patch helper keyed by UID, observed generation and deletion state. On conflict re-read current status, merge only the owned condition by type and patch with optimistic locking; discard obsolete observations rather than copying them to a new generation, terminating object or new UID. Grant only needed hubconfigs/status verbs. Do not write `ControllerAvailable` or fabricate cleanup evidence.
- [ ] Use envtest with two clients and a forced stale resourceVersion: patch availability concurrently with discovery, assert both survive, existing completion evidence is not erased, and a recreated singleton cannot receive the old update. Run `make manifests` and `make test`; commit.

## Task 4 — Examples, cross-repo acceptance and handoff

- [ ] Update `README.md`, `e2e-test.md` and supported examples in `hack/alert-pipeline-setup.sh` as applicable; show activation both with and without selector, blocked → ready on the same object, and no manually supplied credential source. Check tracked examples and generated CRDs for both retired field names. Align `.ai/spec/what/{system-overview,multicluster-testing}.md`; remove planned markers only for behavior actually implemented.
- [ ] Through OLS-4432, record the producer/consumer acceptance matrix: absent/active/terminating × supported/unsupported/unknown, independently enabled/disabled workflow opt-in. Verify the hub's gates here; verify actual platform/runtime decisions in operator tests, not a duplicate hub state machine. Identify the owning follow-up and test for each consumer-only cell before sign-off.
- [ ] Hand the acknowledgement contract and restart cases to OLS-4660/4787 (drain producer) and OLS-4661 (protected startup, pre-ack restart retains shutdown runtime; post-ack restart removes runtime; release finalizer only after absence). Hand the reviewed, merged hub CRD revision to OLS-4430 for bundle sync. Do not report those integration tests as passing based on schema tests.
- [ ] Run `make fmt vet build test lint`, regenerate with `make generate manifests` and verify no unexpected diff. Review tracked changes only; commit docs and report separately what was verified here and what awaits cross-repo verification.
