<!--
Copyright The containerd Authors.

Licensed under the Apache License, Version 2.0 (the "License").
You may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
-->

# Pod checkpoint and restore

This document describes the CRI APIs and sandbox-controller interfaces for
Pod checkpoint and restore in containerd. The checkpoint mechanism depends
on the selected backend. The detailed walkthrough covers the built-in Linux
`podsandbox` controller with the runc v2 shim and CRIU.

On Linux, CRI checks the selected controller and runtime executable before
creating resources or pausing containers. The built-in
controller requires a runc v2 shim that advertises the Pod operation completion
barrier, using the handler's actual runtime options. Older shims and unsupported
handlers return `Unimplemented` before native work begins.

The daemon and shim journal operation ownership and cancellation fences outside
task bundles. Cancellation waits for admitted native work and cleanup. If a
restart or native failure leaves work uncertain, cancellation returns an error
and retains ownership so callers cannot treat a disconnected RPC as completion.

Checkpointing saves selected running containers so their processes can later
continue from the captured state. Checkpoint leaves the source containers
running after capture. Restore creates a new sandbox and new container
identities instead of replacing the original Pod in place.

Restore has two stages: `RestorePod` prepares every native task and its IO in
`CREATED` state, then `StartContainer` runs each captured process. Keeping these
stages separate lets the caller complete pre-start setup before execution.

## Checkpoint storage boundary

On Linux, the CRI plugin
checks the selected runtime and running source shim for checkpoint storage
isolation before binding a capture operation. Native Sandbox API runtimes must
report `checkpoint_storage_isolation` in their checkpoint capabilities. A runtime advertising this bit keeps all bulk
checkpoint writes on the caller's output filesystem, including under `ENOSPC`,
`EDQUOT`, and inode exhaustion.

The built-in controller places CRIU images, work logs, an operation-local content
store, writable-layer diffs, and final exports under the output directory. It
uses the walking differ with that local content store instead of the daemon's
global differ and content store. CRI application log staging uses anonymous files
on the pinned output filesystem. Bounded operation and shim recovery journals
remain outside bulk storage. Recovery resumes tasks before archive cleanup and
removes local scratch even when the final manifest was already published.

The caller must provision a dedicated filesystem with enforced byte and inode
limits, shared by concurrent captures and retained archives. Containerd does not
format storage or delete retained successful archives. CRI rejects a capture when the selected backend cannot guarantee storage
isolation. Restore reads an existing checkpoint and does not need that
capture capability.

## Interfaces and responsibilities

The CRI plugin owns request validation and the sandbox/container lifecycle.
It delegates checkpoint-format and runtime-specific work to the sandbox
controller selected for the Pod.

| Component | Responsibility |
| --- | --- |
| CRI client, such as kubelet or crictl | Select containers, supply configs |
| CRI plugin | Validate, create resources, save references, roll back |
| Sandbox checkpoint controller | Capture or prepare backend-specific state |
| Containerd client and task services | Manage checkpoint content and tasks |
| Runtime backend | Save and restore process or sandbox state |

The relevant CRI operations are:

- `CheckpointPod`: takes a sandbox ID, an explicit nonempty list of running
  container IDs, an output directory and optional backend options. It returns
  an empty success response after publishing the checkpoint.
- `RestorePod`: takes a checkpoint directory, a destination sandbox config,
  one destination config per saved container, an optional runtime handler and
  backend options. It returns the new sandbox ID and container name/ID pairs.
- `StartContainer`: starts an individual prepared container from its saved
  state. `RestorePod` does not start the containers as a group.

Containerd assigns an internal operation ID to each Pod request. Canceling
the original RPC interrupts the operation. If the caller's deadline expires
before cleanup finishes, containerd retains ownership and retries cleanup
independently. A successful restore keeps its destination sandbox identity
reserved through preparation and subsequent starts until sandbox removal. When
the journal reaches capacity, containerd can reclaim completed capture IDs and
internal IDs after cleanup has settled. It retains earlier caller-supplied
IDs and operations whose outcome is still uncertain.

Both Pod RPCs require a finite, unexpired caller deadline and an absolute
checkpoint path on the runtime host. Option keys and checkpoint formats are
backend-specific. The built-in pause-container backend currently rejects
every nonempty checkpoint or restore options map.

`CheckpointPod` does not automatically select every container in the Pod.
The caller chooses the set. The current `crictl checkpointp` command selects
all containers that CRI reports as running in the sandbox.

Runtime selection has two parts. A CRI runtime-handler name, such as `runc`,
selects a configured runtime type and sandbox controller. Checkpoint uses the
source sandbox's stored controller. Restore resolves the destination handler.
`--runtime=runc` names the handler, not the runtime type
`io.containerd.runc.v2` or the controller name `podsandbox`.

Native CRI sandbox controllers implement the Sandbox API lifecycle,
`CheckpointOperationController`, `CheckpointQuiesceController` and
`CheckpointCapabilityController`. Support is checked for the selected runtime
and options before CRI creates resources. Quiescence must fence and join admitted
work while preserving adopted applications for ordinary graceful container stop.
An unsupported controller returns `Unimplemented` before CRI creates resources.

Normal sandbox stop first quiesces operations, then joins each application stop.
Only then may it cancel the remaining native operation work. CRI records that
separate destructive acknowledgment before disposing the native owner or deleting
owned inputs. A quiescence acknowledgment, a missing shim or a NotReady sandbox
is not proof of destructive cancellation. The built-in controller retains an
operation-owned infra task after its exit event until this acknowledgment; the
exit event itself is published without waiting for upper resource removal.

Controllers can prepare restore state without a containerd task checkpoint
image. They leave `TaskCheckpointImage` empty in that case. Every backend
must still leave destination containers prepared for later `StartContainer`
calls, without starting the captured processes during `RestorePod`.

For a native sandbox, CRI calls the controller’s `Restore` method once with the destination
container IDs and stable names. It supplies the destination configurations
and pinned image identities in the CRI restore extension. Subsequent
container and task creation use those IDs and supply the final OCI specs.
The pause controller instead prepares task checkpoint images after container
creation. The detailed restore sequence below describes this pause path.

## Runtime backends

The built-in `podsandbox` controller supports `io.containerd.runc.v2`.
It uses runc and CRIU to capture Linux process state. The capture sequence,
directory layout and recovery markers below describe this backend.

Other sandbox controllers can use their own checkpoint engines and formats.
A native shim must implement Checkpoint and Restore on the primary Sandbox
service, prepare each application for its individual start, and implement the
capability and operation-lifetime interfaces described above. CRI checks the
capabilities of the selected runtime and options. The runtime handler name
alone cannot establish support for a particular gVisor or Kata build.

## Configuration and prerequisites

The CRI runtime configuration controls container and Pod checkpoint/restore:

```toml
[plugins.'io.containerd.cri.v1.runtime']
  enable_checkpoint_restore = true
```

On Linux, an unset setting enables the feature. The Pod implementation is
Linux-only. The old `enable_criu` setting remains a deprecated alias. Setting
the two options to different values prevents the CRI runtime plugin from
loading. See [CRI configuration][config] for migration details.

The following prerequisites apply to the built-in pause-container backend.
The generic CRI entry points do not perform the CRIU availability check.

- The runc v2 shim (runtime type `io.containerd.runc.v2`) and runc
  checkpoint/restore support. Containers of other runtime types are rejected
  with `Unimplemented`. Other controllers must check their own runtime
  requirements.
- CRIU 3.16 or newer, discoverable through the shim's effective executable
  search path. The backend caches the availability/version check.
- A running sandbox and running selected containers, with matching CRI and
  runtime task state.
- A dedicated Pod cgroup parent in the sandbox configuration. With the
  cgroupfs driver, it must be a clean, absolute path within the cgroup
  hierarchy, such as `/my-pod`, rather than `/sys/fs/cgroup/my-pod`. With the
  systemd driver, the last element names the Pod slice, which is expanded as
  runc expands it: `kubepods-burstable-pod123.slice` is
  `/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod123.slice`.
  The root cgroup and root slice are rejected. The backend checks the selected
  containers' and pause container's actual OCI cgroup paths.
- A usable cgroup v2 freezer, or the cgroup v1 freezer controller. The Pod
  parent must not already be frozen or transitioning when capture begins.
- An existing, empty, absolute output directory whose final component is a
  real directory, not a symlink. Its filesystem must support directory locks
  and directory syncing.

The CRI caller creates and protects the checkpoint directory. For a Kubernetes
`PodCheckpoint`, kubelet creates it before calling CRI. With direct `crictl`
use, the operator creates it on the runtime host. A private directory with
mode `0700` is appropriate: the files contain process memory and saved
configuration. Containerd writes its metadata and archives with mode `0600`.
Structural validation does not authenticate a checkpoint's origin. Access to
checkpoint data must remain controlled by the trusted node operator.

## Checkpoint sequence

The source sandbox remains the same sandbox throughout checkpointing.

1. **Resolve and reserve the request.** CRI resolves the sandbox and the
   selected container IDs. It rejects an empty selection, duplicate IDs,
   containers from another sandbox and containers that are not running, then
   passes their configuration and status to the controller. Reservations prevent
   overlapping checkpoint operations on those containers.

2. **Validate the backend inputs.** The controller checks that container IDs
   and names are unique, that each container belongs to the sandbox and is
   running, and checks CRIU, runtime tasks, cgroup membership and
   output-directory requirements. It reserves the sandbox transaction and locks
   the output directory against other checkpoints. Cgroup parents containing
   containerd itself are rejected. The current format permits at most 1,024
   selected containers.

3. **Save recovery information.** Containerd durably publishes a separate
   recovery marker before writing `pod-config.json` or requesting a freeze.
   A previous unfinished checkpoint of the sandbox must first be recovered.

4. **Establish the capture point.** The controller freezes the entire Pod
   parent cgroup and waits for confirmation. It then pauses every selected
   runtime task and verifies that each reports `Paused`. Finally, it thaws
   the parent cgroup. The selected task cgroups remain paused. The sandbox
   and unselected descendants can run again.

5. **Capture selected containers.** While the selected tasks remain paused,
   the controller checkpoints each container sequentially. It saves runtime
   metadata, task state and the writable-layer diff in a temporary containerd
   checkpoint image. The task request reaches the runc shim and CRIU through
   `runc checkpoint`. The writable layer is captured afterward so it includes
   filesystem operations completed while CRIU seizes the tasks. The source task
   is not requested to exit, and file-lock handling is enabled. Base-image
   contents are not included.

6. **Resume the source.** Once every capture finishes, the controller resumes
   the selected tasks and verifies their state. It durably records that the
   resume phase has completed. The source can now continue changing while
   the captured images remain fixed.

7. **Export and publish.** Containerd exports one OCI archive per selected
   container, then writes `checkpoint-manifest.json` last. Archive export
   therefore happens outside the interval in which the selected tasks are
   paused. Deferred cleanup removes temporary image records and the recovery
   marker, retrying failed cleanup as described below.

The initial parent freeze stops all descendants, but only the requested
containers are captured. An unselected container's process state is not part
of the checkpoint. The pause container is recreated through the normal sandbox
lifecycle during restore.

## Checkpoint files

The pause-container backend writes this directory layout:

```text
checkpoint-directory/
  containerd-checkpoint/
    pod-config.json
    container-<sha256-of-source-container-id>.tar
    container-<sha256-of-another-source-container-id>.tar
    checkpoint-manifest.json
    cri-logs/
```

The version-2 manifest records the original sandbox ID and each selected
container's name, original ID, archive filename, CRI configuration and CRI
status. `pod-config.json` stores the source sandbox configuration.

Each `.tar` is an OCI archive containing a containerd checkpoint index and
content blobs for runtime/task data, the saved OCI specification,
checkpoint options and the writable-layer diff. It is not the legacy
`CheckpointContainer` forensic archive. The destination still needs the base
container images in its local image store.

Archives are written to temporary files, synced, renamed to their final names
and followed by a directory sync. Metadata uses an atomic file writer and
directory sync. CRI gives the backend an empty private directory on the output
filesystem. Once the backend files and CRI logs are durable, CRI renames that
directory to `containerd-checkpoint` and syncs its parent. Recovery removes an
interrupted capture's private directory after the backend has settled. Restore
also accepts earlier archives with the files directly in the output directory.
Callers should treat the directory as a runtime-owned format and pass it back
unchanged to `RestorePod`.

Writes and live cleanup use an open directory handle so replacing the output
path cannot redirect them into another directory. Recovery records the device
and inode and checks that identity before removing partial output.

On a failed request, cleanup attempts to remove partial output while keeping
the caller's directory. Cleanup failures retain the recovery marker for retry;
another checkpoint cannot claim that directory until cleanup completes. A
replacement directory is left untouched, and another checkpoint requires an
empty output directory.

The writable-layer diff covers the container snapshot. It does not back up
external mounted-volume contents or external services. Restoring those
resources, or coordinating them with the captured processes, is the caller's
responsibility.

## Restore preparation

`RestorePod` creates a fresh sandbox and containers using the ordinary CRI
lifecycle. With the built-in pause-container backend and runc, preparation
then proceeds as follows:

1. **Check initial prerequisites.** CRI checks the deadline, absolute checkpoint
   path, feature setting, request configs, unique container names and runtime
   handler/controller selection. Every base container image must be locally
   available. CRI resolves and pins each immutable image ID before preparing
   the sandbox. `RestorePod` does not pull those images or apply their
   image-pull policy. Normal sandbox creation can still pull a missing pause
   image.

2. **Create destination resources.** CRI calls `RunPodSandbox`, then
   `CreateContainer` for every supplied container config. These allocate new
   sandbox and container IDs and prepare the destination environment and
   snapshots. Each created container must still use its pinned image ID;
   changing a tag during preparation fails restore. The sandbox is running,
   but the containers remain `CREATED`.

3. **Read and validate the checkpoint.** The controller opens the checkpoint
   directory read-only and validates the manifest and saved configs. It uses
   bounded reads and regular-file/no-follow checks, and validates the
   checkpoint index, its descriptors and their annotations. Expanded blob sizes
   and counts are bounded, and referenced blobs must be included in that
   container's archive even if they are already cached locally. Archive content
   is unpacked by containerd's content import and archive applier, which keep
   paths inside their targets. The supplied container names
   must exactly match the complete saved set, independent of request order.

4. **Check compatibility.** The backend compares sandbox Linux security
   context, sysctls and ordered port mappings. For each container it compares
   working directory, TTY setting and Linux security context. It also compares
   the resolved base-image configuration
   digest and runtime type with the checkpoint. Different tag/reference strings
   may resolve to the same image.

5. **Prepare the snapshots and task images.** The controller imports each
   archive under a deterministic temporary image name and applies its
   writable-layer diff to the newly created container snapshot. Import leases
   and content-reference labels retain the required blobs.

6. **Prepare tasks and commit the restore.** CRI verifies that the controller returned
   exactly the expected names and newly created IDs. It durably saves each
   prepared image reference as `TaskCheckpointImage`, creates the task with
   that image and verifies its `CREATED` state. After all tasks are prepared,
   CRI commits the transaction and returns the sandbox and container IDs.
   The captured processes resume when their tasks are started.

Checkpoint-format and detailed compatibility validation happen after normal
resource creation. If preparation fails, the controller attempts to delete
its imported images and CRI attempts to remove the new sandbox and containers.
Cleanup failures are included in the returned error. The original checkpoint
directory is neither rewritten nor deleted by restore.

The destination Pod can have a new identity and hostname. Container command,
arguments and environment may differ from the saved configuration, including
expanded Downward API values, but they do not replace the captured process's
argv or environment. CRIU resumes that saved process
rather than launching a fresh entrypoint. Other restore prerequisites depend
on the runtime and workload.
These checks do not establish compatibility with every host or kernel.

Before applying the writable-layer diff, the pause-container backend compares
the captured and destination OCI process credentials, capabilities, resource
limits, device assignments, ordered device-cgroup rules, `no_new_privs`,
AppArmor profile, SELinux label and resolved seccomp policy.
Restore fails if these settings differ, including when a referenced seccomp
file changes without its CRI reference changing. A newly allocated SELinux MCS
category can therefore prevent restore. Matching these settings does not
authenticate arbitrary CRIU process images; checkpoint artifacts must come
from a trusted source.

## Container logs

The CRI plugin saves the selected containers' active CRI log files in a
`cri-logs` subdirectory alongside the backend checkpoint. It captures a
stable prefix before dispatching the backend checkpoint, preserving the
original record bytes, timestamps, stdout/stderr identifiers and partial-line
tags. Rotated files are not included. This matches the active-file history
shown by `kubectl logs` and the current-log scope of `CheckpointContainer`.

The log prefix and process snapshot have different boundaries. Output still
buffered in the application, runtime IO or CRI logger when the log snapshot
is taken is not included, nor is output emitted during the later capture.
Capturing logs after the backend returns would include output newer than
the saved process state, which could appear twice after restore. Complete
log history through the process snapshot requires a backend quiescence and
IO-drain protocol beyond the current checkpoint interface.

Before creating destination resources, restore validates the log inventory,
container names, sizes and checksums. After backend preparation, CRI installs
each history file at the destination container's fresh log path before
opening that container's logger. Newly emitted output appends to the saved
records. The source Pod UID and host log paths are not reused. A destination
with logging disabled does not install a history file.

Restore never replaces an existing destination log. A durable ownership
record and a temporary hard link retain the restored inode until the
container starts or is removed. Failed, unstarted restore cleanup removes
only its own log; successful start retires that ownership while preserving
the log for the normal kubelet retention and rotation lifecycle. Missing,
corrupt or incompatible log history causes restore to fail rather than
silently discard the saved logs. Checkpoints created without the CRI log
inventory must be recaptured before using this restore path.

## Interrupted restores

CRI records restore intent in the durable sandbox store before allocating the
sandbox lease, network namespace or runtime resources, and marks each
container it creates for the restore as pending. CRI clears that mark after
creating the task and verifying its state. `RestorePod` commits the sandbox
transaction once every task is prepared. `StartContainer` rejects a pending container
without changing it from `CREATED`.

At startup, CRI removes incomplete restore transactions through its normal
sandbox/container removal paths, including controller-owned checkpoint image
cleanup. This runs after store recovery and NRI registration, before CRI accepts
requests, even if checkpoint/restore was disabled in the meantime. Cleanup
failure is logged and retains the transaction for later cleanup without
blocking CRI initialization. Containers belonging to an incomplete restore
remain pending and cannot be started. A later startup retries cleanup; resources
that failed to load are retained for diagnosis. Recovery does not treat a
missing in-memory entry as successful removal.

Committed restores survive restart. Their containers stay `CREATED` and
restore their processes when started.

The pause controller labels imported checkpoint images with their destination
sandbox before applying writable-layer data. Sandbox teardown can therefore
remove images even when a crash prevented CRI from receiving their references.
Other controllers remain responsible for cleaning up their own prepared state
through their sandbox lifecycle.

## Starting a restored container

The caller performs required pre-start setup, then calls `StartContainer` for
each returned container ID. CRI looks up the prepared task and checks that it
is still in the created state.
Normal CRI start handling, including the NRI start callback, runs before the
task is started.

For the runc v2 shim, the task initially has checkpoint-specific created
state. Its `Start` operation invokes `runc restore`. This is when CRIU restores
the saved process and execution begins. File-lock restoration is enabled.
Consequently, a successful `RestorePod` response proves preparation completed,
not that the eventual process restore will succeed.

The diagram shows the built-in runc/CRIU path:

```mermaid
sequenceDiagram
  participant Caller as CRI client
  participant CRI as CRI plugin
  participant Controller as Sandbox controller
  participant Runtime as Shim / runc / CRIU
  Caller->>CRI: CheckpointPod(selected IDs, output path)
  CRI->>Controller: Checkpoint
  Controller->>Controller: Freeze Pod parent cgroup
  Controller->>Runtime: Pause selected tasks and verify state
  Controller->>Controller: Thaw Pod parent cgroup
  Controller->>Runtime: Capture each paused container
  Controller->>Runtime: Resume source tasks
  Controller->>Controller: Export archives and publish manifest
  Controller-->>CRI: Checkpoint complete
  CRI-->>Caller: Success
  Caller->>CRI: RestorePod(path, destination configs)
  CRI->>CRI: RunPodSandbox, then CreateContainer
  CRI->>Controller: PrepareRestoreContainers
  Controller-->>CRI: Prepared snapshots and task images
  CRI->>Runtime: Prepare each task with its checkpoint image
  CRI-->>Caller: New IDs with containers CREATED
  Note over Caller: Complete required pre-start setup
  Caller->>CRI: StartContainer(new container ID)
  CRI->>Runtime: Start prepared task and restore process
  Runtime-->>CRI: Restored process running
  CRI-->>Caller: Start success
```

After successful start, CRI deletes the consumed task checkpoint image and
clears its stored reference. Cleanup failure is logged and retried during
daemon recovery or container removal. A daemon restart preserves the image
references of unstarted `CREATED` containers so they can still be restored.
Removing a prepared container also cleans up its image.

Restore checkpoint-image deletion waits for containerd garbage collection.
Content still referenced by another image or lease is retained.

A failed start follows normal CRI failure handling and can leave the container
`EXITED`. Callers should not assume that starting the same ID again retries
the restore. The checkpoint directory remains available for another
`RestorePod` operation with new destination resources.

## Interrupted checkpoints and recovery

Recovery markers are separate from the caller's checkpoint directory. They
live under the pause-controller plugin root in
`checkpoint/pod-checkpoint-freezes/`. A marker records the containerd
namespace, sandbox ID, Pod cgroup parent, selected IDs, canonical output path,
output directory identity and whether the source tasks have resumed. Markers
are written to temporary files and renamed into place, and updates and removal
are synced, so recovery can distinguish runtime recovery from image cleanup.

On failure or cancellation, checkpoint cleanup attempts to thaw the parent
and resume affected tasks using a separate bounded cleanup context in the
request's namespace. Failed operations retain the marker for another attempt.
Within the running daemon, retries retain completed thaw and resume progress,
so a failed marker update cannot replay a successful resume. After a daemon
restart, recovery derives its work from the durable marker.

At startup, the controller retries markers that predate operation IDs.
For a marker with an operation ID, CRI schedules cleanup after loading its
stores. The owner settles native work before resuming the source or releasing
checkpoint files. A cleanup failure retains the marker for another attempt.
Running, exited and missing tasks do not need resuming. Recovery does not
recreate or restart them. A marker with `tasksResumed=true` requires only
output/image cleanup. Recovery keeps published checkpoints and removes known
partial-output files, including temporary metadata files, when the manifest is
absent. The recovery marker is persisted before any output files are created.
Older markers without a saved output directory identity cannot safely authorize
file removal. Recovery leaves their output untouched; partial files from those
markers may require manual removal.

Independent clients must not pause the selected tasks or freeze their Pod
cgroup while checkpoint recovery is pending. The task API has no pause-owner
token. After a daemon crash between resuming tasks and saving that phase, or
a runtime error after applying a resume, recovery cannot distinguish a
checkpoint pause from a pause requested by another client. In-memory progress
does not remove that ambiguity across a daemon restart.

## Example with crictl

Use a crictl build that includes `checkpointp` and `restorep`, configured for
the target runtime and image endpoints. The checkpoint path is on the runtime
host. Choose timeouts large enough for both capture and the later process
restore.

Create an empty output directory before calling `checkpointp`. Containerd
requires that directory to exist. Mode `0700` restricts access to its owner.
The example assumes the parent directory already exists:

```sh
mkdir -m 0700 /var/lib/pod-checkpoints/example
crictl --timeout=120s checkpointp \
  --path=/var/lib/pod-checkpoints/example POD-ID

# Pull each required base image before restore.
crictl pull IMAGE-REFERENCE
crictl --timeout=120s restorep \
  --pod-config=restored-pod.json \
  --container-config=app.json \
  --container-config=sidecar.json \
  --output=json \
  /var/lib/pod-checkpoints/example > restored.json

jq -r '.restoredContainers[] | [.name, .containerId] | @tsv' restored.json

# Complete pre-start setup, then use the returned container IDs.
crictl --timeout=120s start APP-CONTAINER-ID SIDECAR-CONTAINER-ID
```

Supply one container config for every saved container, with matching metadata
names and compatible destination settings. Use `--runtime` on `restorep` when
the default handler is unsuitable. JSON or YAML output includes the container
IDs. The default summary prints only the new sandbox ID.

## Scope and limits

- The existing [`CheckpointContainer` RPC][legacy] captures one container into
  a forensic archive. Its format is different from the Pod directory format,
  and it has no paired `RestoreContainer` CRI RPC.
  Kubelet creates the parent storage directory and passes an archive filename.
  Containerd creates the archive file and its internal staging directory.
  The Pod API instead receives an existing, empty output directory.
- The built-in pause-container backend uses defaults that disable open-TCP,
  external-Unix-socket and terminal checkpoint options. The Pod options maps
  cannot currently enable them. Supported process resources depend on the
  runtime and CRIU, not just the presence of the CRI methods.
- Capturing memory and writable-layer changes does not checkpoint a cluster,
  copy mounted volumes, or coordinate external storage and services.
  Destination networking and mounts are created through the normal lifecycle.
- The source snapshotter is recorded in the checkpoint index, but the backend
  does not enforce destination snapshotter equality. That does not establish
  compatibility with every snapshotter combination.
- Scheduling, checkpoint-data transport, access authorization and workload
  coordination belong to the caller. Matching runtime types and image identity
  checks alone do not guarantee cross-host or cross-kernel restore.

## Source map

- [CRI entry points][entry]: request validation, resource creation, controller
  dispatch, exact restore-result matching and rollback.
- [Controller interface][interface]: the optional capability and ownership of
  prepared task checkpoint images.
- [Pause-controller capture][backend] and [restore][restore]: checkpoint
  layout, capture, import, writable-layer application and compatibility
  checks.
- [Cgroup freezer][freezer] and [checkpoint recovery][rec]: freezing,
  task pause/resume, durable markers and restart recovery.
- [Container start][start], [removal][remove] and [daemon recovery][restart]:
  consuming, retaining and deleting task checkpoint images.
- [Client checkpoint][client] and [runc shim start state][shim]: runtime
  checkpoint options and the deferred process restore.
- [Sandbox API][sandbox-doc], [CRI architecture][architecture] and
  [CRI configuration][config]: related design and configuration documentation.

[entry]: ../../internal/cri/server/sandbox_checkpoint_api.go
[interface]: ../../core/sandbox/controller.go
[backend]: ../../internal/cri/server/podsandbox/sandbox_checkpoint_linux.go
[restore]: ../../internal/cri/server/podsandbox/pod_restore_linux.go
[freezer]: ../../internal/cri/server/podsandbox/pod_cgroup_freeze_linux.go
[rec]: ../../internal/cri/server/podsandbox/pod_checkpoint_recovery_linux.go
[start]: ../../internal/cri/server/container_start.go
[remove]: ../../internal/cri/server/container_remove.go
[restart]: ../../internal/cri/server/restart.go
[client]: ../../client/container.go
[shim]: ../../cmd/containerd-shim-runc-v2/process/init_state.go
[sandbox-doc]: ../sandbox-api.md
[architecture]: architecture.md
[config]: config.md
[legacy]: ../../internal/cri/server/container_checkpoint_linux.go
