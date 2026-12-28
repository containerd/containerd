# CRI VM Restore on 41 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Repair and verify the CRI checkpoint → new-Pod whole-VM restore path across containerd and Kata without disturbing the active 41 workload.

**Architecture:** Keep containerd's trusted manifest resolver and persistent Prepare/Bind/RequireBound sessions as the CRI admission boundary. Keep new host task IDs separate from snapshot guest container IDs and init exec tokens. Make individually testable repairs before enabling a real restore; declarations and mocked tests never substitute for runtime compatibility or device ownership evidence.

**Tech Stack:** Go, containerd v2 CRI, Kata Go shim/virtcontainers, Firecracker, devmapper, Linux amd64, Paramiko SSH with pinned known_hosts.

**Spec:** The scope and acceptance contract below record the user's instructions and the implementation choices made in this session; no separate approved design is claimed.

## Scope and Acceptance Contract

- User-selected entry: Kubernetes / CRI; destination: a new Pod restoring a whole VM.
- User-selected test environment: 41 (master 10.50.6.41, compute 10.50.6.6).
- User authorized implementation in both existing worktrees and tests, but no commit/push.
- Implementation choice: execute natively in this session, one red/green cycle at a time.
- Implementation choice: first cross-compile Linux test executables locally and run them in a unique unprivileged directory on 41. No system Go upgrade is required for this stage.
- Acceptance of the final feature requires a dedicated source Pod, a new target Pod, memory-only state continuation, paused-window rootfs consistency, distinct host IDs/network identity, correct init/exec I/O/wait/signal, and rejection rather than cold fallback for invalid restore inputs.
- Until trusted publication/profile/device proof and deployment prerequisites are implemented and verified, report partial progress, not end-to-end completion.
- Supported topology in this milestone: exactly one CRI infra container and one workload container. Additional sidecar, workload or retained init-container records are rejected before the checkpoint pause. The source schema, two-role disk manifest and one-time workload adoption do not support general multi-container Pods; exporting only a selected workload would misrepresent the whole VM snapshot.

## Global Constraints

- Preserve existing modified/untracked files in both repositories; inspect before editing.
- Do not stage, commit, push, reset, or clean.
- Do not replace active binaries/configuration, restart containerd, or pause/checkpoint/restore/delete the existing business Pod/VM.
- Use pinned SSH host keys; do not print credentials or embed them in artifacts.
- Do not fabricate `verified` profiles, BOM digests, evidence, leases, snapshot identities, or device ownership.
- Do not weaken manifest/session admission or turn restore errors into cold creation.
- Active compute runtime uses `/opt/kata-166-sync-20261012/` and Firecracker/Jailer 1.7.0; another installation's version is not evidence for it.
- containerd requires Go 1.25.0; Kata requires Go 1.25.13. Preserve dependency manifests/vendor trees unless a necessary dependency repair is separately demonstrated.

## Review Focus

1. New host IDs must not replace old init exec IDs, and new exec IDs must remain unchanged (Task 2).
2. Missing or mismatched source infra/workload identity must fail before a guest RPC or target VM is started (Task 3).
3. Non-CRIU runtimes must not be rejected solely because CRIU is absent, while runc behavior remains unchanged (Task 4).
4. Empty/default and explicit first checkpoint states must produce usable descriptors; incremental/last states retain their existing semantics (Task 4).
5. A digest-bound declaration alone must never authorize unproven disk clones or an incompatible Firecracker/BOM (Task 5).

---

### Task 1: Linux Baseline on 41

**Files:** Existing `plugins/services/tasks/checkpoint_packaging_test.go`, `internal/cri/restoreintent/*_test.go`; adjacent Kata `src/runtime/pkg/containerd-shim-v2/standalone_restore_identity_test.go`.

**Interfaces:** Consumes existing Go package tests. Produces Linux test output plus executable hashes and exact source worktree identities, not deployment evidence.

- [x] Compile containerd tasks and restoreintent test executables using `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go test -mod=readonly -c`.
- [x] Compile Kata shim tests the same way; if CGO or missing cache prevents this, record the exact blocker before selecting an isolated Linux build alternative.
- [x] Upload executables into a unique `/home/bocloud/...` directory, check SHA-256 matches, and execute with explicit `-test.run` and `-test.timeout` as the unprivileged test user.
- [x] Record baseline passes/failures. Do not execute tests that require manipulating active runtime paths or real business VMs.

### Task 2: Restore Init Identity at the Shim Boundary

**Files:** Kata `src/runtime/pkg/containerd-shim-v2/create.go`; existing `standalone_restore_identity_test.go`, `create_test.go`.

**Interfaces:** Consumes `restoreMetadata.guestContainerID`, `container.cType`. Produces the correct `container.guestProcessID` used by existing `initProcessID()`, I/O, wait and signal paths.

- [x] Run existing `TestStandaloneRestore*` on Linux and confirm failure is an identity mismatch rather than a fixture/environment error.
- [x] Extend regression coverage for restored PodContainer and SingleContainer and unchanged cold-create/new-exec identity. Do not assign the workload identity to PodSandbox.
- [x] Repair only the demonstrated assignment in `create(context.Context, *service, *taskAPI.CreateTaskRequest) (*container, error)`.
- [x] Recompile, upload to a fresh executable name, and run `TestStandaloneRestore*`, `TestCreatePodSandboxPhaseOneRestore`, and restore request/metadata tests.
- [x] Preserve the user's existing tests and document fixture corrections separately from the product fix.

### Task 3: Source Identity Contract for CRI Two-Phase Restore

**Files:** Kata shim checkpoint metadata/restore parsing; `virtcontainers/sandbox.go`, `persist.go`, `persist/api/sandbox.go`; focused tests beside each.

**Interfaces:** Source identities must carry independent infra/workload guest IDs and init exec tokens. The immutable source record is distinct from the new host binding. Existing `VMRestoreConfig` and persisted pending workload state are the integration points; finalize exact fields only after checking the existing manifest publisher/proof implementation.

- [x] Establish whether a real trusted publisher/profile/device-proof implementation exists; do not infer one from tests or plans.
- [x] Add a red test proving deferred infra uses source infra ID/token, not the new host ID or source workload ID. Add a separate-token adoption/persistence test.
- [x] Export source identities from authoritative runtime state and propagate them through both phases, retaining the new host IDs.
- [x] Reject incomplete/conflicting source declarations for the CRI path; keep any explicitly supported legacy standalone contract distinct.
- [x] Run shim identity and virtcontainers restore/adoption/persistence tests on Linux. Do not claim this alone enables trusted whole-VM restore.

### Task 4: Checkpoint Entry and Packaging Consistency

**Files:** containerd `internal/cri/server/container_checkpoint_linux.go`, focused Linux tests; `client/task.go` and task-service packaging tests only where a reproduced failure requires it.

**Interfaces:** Consumes the authoritative container runtime name/type. Produces correct runtime-specific checkpoint preflight/options and first/default-state archive behavior without changing runc incremental behavior.

- [x] Add red tests for runtime-specific CRIU preflight selection and valid runtime option generation using real runtime names from stored CRI container metadata.
- [x] Bypass CRIU-only preflight only for an explicitly identified Kata VM runtime; keep unknown/runc checks unchanged.
- [x] Test default/first-state descriptor behavior through the client before altering client image creation. Preserve explicit non-first states.
- [x] Run Linux checkpoint unit tests, tasks packaging tests and the relevant client tests; record any broader pre-existing build failures separately.

### Task 5: Trusted Publication, Target Assembly, and End-to-End Gate

**Files:** `internal/cri/restoreintent` and Kata manifest/restore integration, plus a focused 41 test harness if implementation prerequisites are met.

**Interfaces:** Consumes real checkpoint artifacts, a measured/admitted runtime profile, authoritative source identities, snapshot/lease/device metadata and per-target ownership. Produces resolver-compatible immutable artifacts and a separate target binding; never synthesizes proof from declarations.

- [ ] Before enabling this path, resolve the producer contract for verified profile evidence, all six BOM components, exactly infra/workload disks, paused-window capture, target clones/leases and ownership checks.
- [ ] Write negative tests for missing profile proof, mismatched BOM, aliased/missing disk ownership, digest mismatch, session replay/conflict and failed rollback. Preserve fail-closed behavior.
- [ ] Implement publication/assembly only against those concrete proofs; do not make the canary work by relaxing existing validation.
- [ ] Prepare isolated canary deployment and rollback instructions. Shared service/config changes remain unexecuted without authorization.
- [ ] Run a real dedicated-source/dedicated-target CRI round trip only after deployment prerequisites and authorization exist. Verify memory continuity, rootfs consistency, new IDs/network, init/new-exec lifecycle and absence of cold fallback.

## Completion Reporting

For each task report: exact changed files, command/host, fresh result, skipped checks and remaining blockers. No commits are part of this plan. A green unit suite is not a successful Firecracker/CRI round trip.

### Status on 2026-10-23

- Tasks 1–4: complete for this partial checkpoint/source-identity repair, including one fresh-context final review and the Important runtime-type finding's observed RED→GREEN fix on 41.
- Task 5: blocked/incomplete. Real measured profile/BOM proof, trusted publication, authoritative target clone/lease/device ownership and an authorized isolated deployment/E2E remain prerequisites. The informational canary gate is not a deployed or verified rollback procedure.
- Latest containerd package evidence on compute 10.50.6.6: client 7, tasks 5, restoreintent 8, server 73 top-level PASS; server 308 total PASS including subtests, no FAIL/SKIP. Kata complete shim: 67 top-level PASS, 3 root-required SKIP; selected virtcontainers subset: 44 top-level PASS. No full virtcontainers or whole-repository suite claim.
- Both production Linux candidates build; affected Linux-target go vet passes. Project-wide make test cannot run locally because make is unavailable (exit127); race/root-only/real VMM checks remain unrun.
- Deferred minors: extended pageServer numeric/range validation; old resolver negative fixtures can reject on missing source before their intended condition.
- Evidence and final review rulings are retained in `.superpowers/sdd/2026-10-23-cri-vm-restore-41/`, including `verification-summary.md`, `final-review-assessment.md` and `progress.md`. These local artifacts are not committed. No stage/commit/push, runtime replacement, service restart or business-VM operation was performed.
