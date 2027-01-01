# Sandbox API

The Sandbox API introduces a first class sandbox primitive for managing groups of containers that share resources
and a common lifecycle. It is entirely based on the existing [Runtime v2](../core/runtime/v2/README.md) shim
architecture, extending the shim model with dedicated sandbox lifecycle management.

## Background

In the Runtime v2 model, containerd launches a shim process for each container. The shim exposes a
[`TaskService`](../api/runtime/task/v3/shim.proto) over a ttrpc (or gRPC) socket, and containerd sends
create/start/stop/delete commands over that connection. This works well for individual containers, but breaks down
when containers need to be grouped into a shared execution environment — a sandbox.

In Kubernetes, a Pod is a group of containers that are scheduled together and share resources such as a network
namespace. To implement this, Kubernetes uses a "pause container" — a minimal container whose sole purpose is to act
as a parent process and hold shared namespaces alive. Application containers then join these namespaces when they
start.

The Sandbox API aims to generalize this concept. It models a sandbox as a parent environment for a group of
containers — one that starts first and ends last, acquiring shared resources (such as a network namespace or an
IP address) that child containers then join.

> [!NOTE]
> The terms "pod sandbox" and "sandbox" refer to different things in this document. A **pod sandbox** is the
> Kubernetes-specific concept used in the CRI plugin and Kubernetes gRPC APIs (e.g. `RunPodSandbox`), traditionally
> implemented via a pause container. A **sandbox** is the general abstraction defined by the Sandbox API — a pod
> sandbox is one possible implementation of it.

Before the Sandbox API, containerd had no first class notion of this grouping. The pause container lifecycle and
sandbox metadata were managed entirely inside the CRI plugin. This approach has several flaws:

- One-size-fits-all: the implementation assumed every sandbox was a pause container. Runtimes with a different
  model, such as VM-based runtimes that manage their own sandbox (VMM), had no way to plug in.

- No extension points: the sandbox lifecycle lived inside the CRI plugin, so runtime authors could not customize
  behavior for their runtime.

- Shim lifecycle tied to tasks: the shim process was created and destroyed with the task, but a sandbox needs a
  shim that stays alive while containers come and go.

The Sandbox API provides an abstraction around pod sandbox implementations, so that runtime authors can provide
their own implementation without having to modify containerd or the CRI plugin. The design goals are:

1. Provide a better abstraction around container grouping to support non-standard use cases, such as microVM-style
   containers, behind a common [`Controller`](../core/sandbox/controller.go) interface.
   See the [`SandboxService`](../api/runtime/sandbox/v1/sandbox.proto) proto definition for the full RPC surface.

2. Make the CRI plugin in containerd less opinionated and free of implementation details. Pause containers are
   expected to become one of the Sandbox API implementations, not a hardcoded assumption.

## Flow

The following sequence diagram shows the flow of CRI calls when kubelet creates a pod with one application
container, using the `shim` sandbox controller. Container-specific details (snapshots, OCI spec, NRI hooks, exit
monitors) are omitted — the focus is on the Sandbox API interactions.

```mermaid
sequenceDiagram
    participant kubelet
    participant containerd
    participant shim

    autonumber

    Note over kubelet,shim: RunPodSandbox

    kubelet->>containerd: CRI RunPodSandbox

    containerd->>containerd: Create sandbox metadata in store
    containerd->>containerd: Create network namespace
    containerd->>containerd: Setup pod network (CNI)

    containerd->>containerd: SandboxController.Create
    Note right of containerd: shim controller launches shim binary
    containerd->>shim: Start shim process
    shim-->>containerd: Socket address
    containerd->>shim: SandboxService.CreateSandbox
    shim-->>containerd: OK

    containerd->>containerd: SandboxController.Start
    containerd->>shim: SandboxService.StartSandbox
    shim-->>containerd: Sandbox PID, endpoint

    containerd->>containerd: Store sandbox endpoint in metadata
    containerd-->>kubelet: PodSandboxId

    Note over kubelet,shim: CreateContainer

    kubelet->>containerd: CRI CreateContainer(PodSandboxId)
    containerd->>containerd: Lookup sandbox metadata
    containerd->>shim: SandboxService.SandboxStatus / Platform
    shim-->>containerd: Status, platform info
    containerd->>containerd: Create container metadata (linked to sandbox)
    containerd-->>kubelet: ContainerId

    Note over kubelet,shim: StartContainer

    kubelet->>containerd: CRI StartContainer(ContainerId)
    containerd->>containerd: Lookup sandbox endpoint
    containerd->>shim: TaskService.Create / Start (reuse sandbox shim connection)
    shim-->>containerd: OK
    containerd-->>kubelet: OK

    Note over kubelet,shim: Container runs inside sandbox namespaces

    Note over kubelet,shim: StopPodSandbox

    kubelet->>containerd: CRI StopPodSandbox
    loop for each container in sandbox
        containerd->>shim: TaskService.Kill / Delete
        shim-->>containerd: OK
        containerd->>shim: TaskService.Shutdown
        shim-->>containerd: OK (the shim keeps running)
    end
    containerd->>containerd: SandboxController.Stop
    containerd->>shim: SandboxService.StopSandbox
    shim-->>containerd: OK
    containerd->>containerd: Teardown pod network
    containerd->>containerd: SandboxController.Shutdown
    containerd->>shim: SandboxService.ShutdownSandbox
    shim-->>containerd: OK (the shim exits)
    containerd-->>kubelet: OK

    Note over kubelet,shim: RemovePodSandbox

    kubelet->>containerd: CRI RemovePodSandbox
    containerd->>containerd: Ensure sandbox stopped
    containerd->>containerd: Cleanup container metadata
    containerd->>containerd: SandboxController.Shutdown
    containerd->>shim: SandboxService.ShutdownSandbox
    shim-->>containerd: OK
    containerd->>containerd: Delete sandbox metadata
    containerd-->>kubelet: OK
```

### Sandbox annotations

CRI sets the `annotations` field of the `CreateSandbox` request to:

- The pod annotations that match the `pod_annotations` list of the runtime.
- The CRI sandbox annotations: `io.kubernetes.cri.container-type` (`sandbox`), `io.kubernetes.cri.sandbox-id`,
  `io.kubernetes.cri.sandbox-name`, `io.kubernetes.cri.sandbox-namespace`, `io.kubernetes.cri.sandbox-uid` and
  `io.kubernetes.cri.sandbox-log-directory`. A CRI sandbox annotation replaces a pod annotation with the same key.

The `options` field holds the pod sandbox configuration with every pod annotation. A sandbox implementation reads pod
annotations from the `annotations` field to honor `pod_annotations`.

### Shutdown behavior for grouped shims

containerd invokes `TaskService.Shutdown` after deleting every task. It may be
invoked multiple times for a grouped shim. It does not mean that the shim must
terminate immediately. The shim should return without terminating while it still
has active tasks. It should terminate only after receiving `TaskService.Shutdown`
when no active tasks remain.

`SandboxService.ShutdownSandbox` is independent from `TaskService.Shutdown` and
shuts down the sandbox instance. The `TaskService.Shutdown` rule above is for a
shim that does not host a sandbox, such as `containerd-shim-runc-v2`. A shim that
hosts a sandbox keeps running after `TaskService.Shutdown`, even when no tasks
remain, until `ShutdownSandbox`.

### Optional sandbox updates

`SandboxController.Update` forwards the updated sandbox metadata object to the shim
via `SandboxService.UpdateSandbox`, together with the fieldpaths that changed. CRI
uses this path for pod level resource updates (`UpdatePodSandboxResources`), where
the new resources and overhead travel as a sandbox extension.

Implementing `UpdateSandbox` is optional. As for any other unsupported shim RPC
(see [Unsupported rpcs](runtime-v2.md#unsupported-rpcs)), a shim that does not
support updates MUST return a `github.com/containerd/errdefs.ErrNotImplemented`
error, which maps to gRPC `codes.Unimplemented`; a shim that does not register
the method at all is answered with the same code by ttrpc. Callers are expected
to tolerate it.

### Optional checkpoint and restore

`SandboxController.Checkpoint` saves the state of a started sandbox and the
selected containers to a directory. The `shim` controller forwards it to the
shim via `SandboxService.CheckpointSandbox`.

The sandbox and its containers keep running after a checkpoint. A client that
wants the sandbox to end with the checkpoint, for example to move it to another
host, sets `stop` in the request. The containers then do not run again after
their state is saved: the runtime terminates them without a grace period and
reports their exits as usual. The sandbox is left in the state it has after
`SandboxController.Stop`, and the client still calls
`SandboxController.Shutdown`.

A checkpoint succeeds only when it is complete and, with `stop`, the sandbox is
stopped. After any error, the client MUST NOT restore from the directory, even
if the files in it look complete. It calls `SandboxController.Status`, whatever
the error code is, because the transport can also produce an error:

- `SANDBOX_READY`: the client can retry the whole checkpoint with a new, empty
  directory.
- `SANDBOX_NOTREADY` or `ErrNotFound`: the client calls
  `SandboxController.Shutdown`. Neither the sandbox nor the checkpoint is
  usable.

The shim makes this answer reliable:

| Failure | Shim |
|---------|------|
| The state cannot be saved | Keeps the sandbox running when it can, with or without `stop`, and returns an error |
| The state is saved, but `stop` fails and all containers still run | Returns an error. The client retries the checkpoint, not only the stop: the containers ran on, so the saved state is stale |
| The checkpoint ended the sandbox or any of its containers, and then failed | MUST stop the sandbox and return `codes.Internal`. From then on it MUST report `SANDBOX_NOTREADY`, even if the stop did not complete |
| The client timed out or lost the connection | Can still be working on the checkpoint. With `stop`, the sandbox can still stop after the client has read its status |

With `stop`, a shim should save the state of all containers before it terminates
any of them, if the runtime can do so without letting a saved container run
again.

A shim runs one checkpoint of a sandbox at a time. While one is in progress, it
MUST return `codes.FailedPrecondition` for another. A client that retries after
a timeout and gets this status waits, reads the status of the sandbox again, and
then retries.

A retry does not help when the request is invalid or the runtime does not
support checkpoints.

`SandboxController.Restore` starts a created sandbox from a checkpoint. A client
calls it in place of `SandboxController.Start`. The `shim` controller forwards it
to the shim via `SandboxService.RestoreSandbox`.

The checkpoint can come from a different sandbox, for example on a different
host, so container IDs can change between checkpoint and restore. Each
container has a stable name, and restore matches the containers to the
checkpoint by name. The restore request carries the name of each container and
its ID in the restored sandbox.

The requests carry only fields that apply to all runtimes: the checkpoint
directory, the containers, and annotations. A feature that is specific to a
runtime or to a client goes in `extensions`, keyed by a unique name.

The checkpoint response can return annotations. The restore response returns the
same sandbox attachments as the start response: the mounts and namespaces for
the containers of the sandbox.

Implementing `CheckpointSandbox` and `RestoreSandbox` is optional. ttrpc answers
a call to a method the shim does not register with gRPC `codes.Unimplemented`,
which containerd returns to the client as
`github.com/containerd/errdefs.ErrNotImplemented`. A shim that registers the
methods and does not support checkpoints MUST return the same status, for
example `errgrpc.ToGRPC(errdefs.ErrNotImplemented)`. The `podsandbox` controller
returns `ErrNotImplemented` as well.

When `RestoreSandbox` fails, the `shim` controller shuts the shim down, as it
does when `StartSandbox` fails. A shim that returns `ErrNotImplemented` keeps
running, and the client can call `SandboxController.Start`.

### Recovery after a containerd restart

The sandbox store is the inventory of the sandboxes and the source of truth
about which ones exist. A record is created before the controller is asked to
create the sandbox and deleted after the controller has shut it down.

- A controller recovers its own backend state in its plugin initialization,
  before it becomes available to the CRI plugin: `podsandbox` loads its pause
  containers and the `shim` controller reconnects to its shims. Recovery never
  creates or starts a sandbox. A sandbox that cannot be recovered is logged
  and skipped. The controller becomes available without it.
- The CRI plugin then replays the store. It logs and skips records with
  missing or unreadable CRI metadata, leaving the records and their sandbox
  directories intact. For each remaining record it queries the controller,
  rebuilds its cache from the record and status, and watches ready and
  unknown sandboxes with `Wait`.
- `Status` is the controller's answer on liveness. It returns the state of a
  sandbox the controller knows about, `SANDBOX_NOTREADY` with the exit time
  once the sandbox stopped, and `github.com/containerd/errdefs.ErrNotFound`
  when the controller does not have an instance for the id: never known, shut
  down, or its shim died. The CRI plugin treats `ErrNotFound` as not ready.
  Any other error leaves the sandbox in the unknown state and it keeps being
  watched.

## Contract between CRI and a sandbox shim

This section defines the responsibilities of the CRI plugin and of a shim behind the `shim` controller. It
applies to Linux pods. The messages are defined in the [service](../api/runtime/sandbox/v1/sandbox.proto) and
[types](../api/types/sandbox.proto) protos.

The [pause-less runc shim](#pause-less-runc-shim) is the in-tree implementation of this contract. The contract does not
apply to the `podsandbox` controller, which backs each pod sandbox with a pause container.

### Create request

CRI resolves the pod configuration before it calls `CreateSandbox`. The shim reads the result from these fields:

| Field | Content |
|-------|---------|
| `sandbox.config` | `SandboxConfig`: hostname, DNS, pod resources, network namespace path, cgroup parent, SELinux labels, namespace scopes, ID mappings |
| `sandbox.extensions["containerd.types.RuncSandboxConfig"]` | `RuncSandboxConfig`: sysctls and `oom_score_adj`, for runc-style sandbox shims |
| `annotations` | See [Sandbox annotations](#sandbox-annotations) |

A shim uses its own default for an unset field of `SandboxConfig`. An empty `dns` message requests an empty resolver
configuration.

CRI sends `RuncSandboxConfig` to every sandbox on Linux. Shims can ignore this extension if it is not applicable to
them.

The `options` and `netns_path` fields are deprecated. containerd still sets them for existing shims.

The `sandbox` field was added in containerd 2.5. A shim that supports it sets
[`CAPABILITY_SANDBOX_CONFIG`](shim-capabilities.md#capability_sandbox_config).

### Start response

The shim returns `SandboxAttachments` from `StartSandbox`, even when the message is empty. CRI stores the attachments
with the sandbox and uses them for each container of the pod. After a containerd restart, CRI reads them from the
sandbox store.

- `linux_namespaces` lists the scope of each namespace type, at most once per type. A container joins the `path` of a
  `SCOPE_SANDBOX` entry. The paths must stay valid until the sandbox stops.
- `mounts` lists bind mounts for each container. Each mount has an absolute source on the host and a unique absolute
  target in the container. The shim leaves the mount options empty. A container's own mount at the same target takes
  precedence.

CRI finds the namespaces of the pod in the attachments. The shim can leave the `pid` field of the response at 0. The
`spec` field is deprecated in favor of `attachments`.

### Who does what

The user, IPC, UTS and PID namespace rows and the sysctl and OOM score rows apply to a shim that uses the namespaces of
the host kernel. Any other shim, such as a VM-based one, returns an empty `linux_namespaces` list. The remaining rows
apply to every shim. Returning the `/etc` files and `/dev/shm` is optional. CRI mounts the ones that the shim returns.

| Resource | CRI | Sandbox shim |
|----------|-----|--------------|
| SELinux labels | Allocates the process and mount labels of the pod and reserves the MCS level. Sends an empty process label for a privileged pod. Sets the labels of each container. | Applies the labels to the sandbox process and its mounts. Does not allocate labels. |
| Network namespace | Creates it, runs CNI, and removes it after `StopSandbox`. Sends an empty path for a pod on the host network. | Uses the namespace at `config.netns_path`. Does not run CNI or remove the namespace. |
| User namespace, when requested by the pod | Sends the ID mappings of the pod. For a pod with its own network namespace, creates the user namespace as the owner of that network namespace. | Uses the owner of the network namespace. For a pod on the host network, creates the user namespace from the ID mappings. Returns its path. |
| IPC, UTS and shared PID namespaces | Sends the scope of each namespace. Joins containers to the returned paths. | Creates the `SCOPE_SANDBOX` namespaces, keeps them alive until the sandbox stops, and returns their paths. |
| Per-container PID namespace | Requests it in the OCI spec of the container. | Returns the `pid` entry with `SCOPE_CONTAINER`. |
| Hostname | Sends the pod hostname, or an empty value when the pod does not set one. | Sets the hostname when the pod has its own UTS namespace. Uses its own default for an empty value. |
| `/etc/hostname`, `/etc/hosts`, `/etc/resolv.conf` | Sends the DNS configuration. Mounts the files into containers, relabeled and with the ID mappings of the pod. | Creates the files, returns them as `mounts`, and removes them. |
| `/dev/shm` | Mounts it into containers, relabeled and always writable. Uses the `/dev/shm` of the node for host IPC. | Creates the tmpfs, returns it as a mount, and unmounts it. Does nothing for host IPC. |
| Other attachment mounts | Bind-mounts them. Does not relabel them or apply ID mappings. | Sets the ownership and the SELinux label of the source. |
| Sysctls | Sends the pod sysctls. For a pod with its own network namespace, adds the defaults from the CRI configuration (`enable_unprivileged_ports`, `enable_unprivileged_icmp`). | Applies them to the namespaces of the pod. Does not add defaults. |
| OOM score | Sends the `oom_score_adj` of the sandbox process. Sets the value of each container in its OCI spec. | Applies the value to the sandbox process. |
| Cgroups | Sends the cgroup parent, which kubelet creates and limits. Sets the cgroup path of each container. | Places the sandbox process under the cgroup parent. Reports the pod usage from `SandboxMetrics`. |
| Pod resources | Sends the limits in `config.resources`, without the pod overhead. Sends updates through [`UpdateSandbox`](#optional-sandbox-updates), which lists only `extensions` as updated. | Uses the limits if it needs them, for example to size a VM. Does not write them to the cgroup parent, which kubelet manages. |
| Pause image | Pulls it if it is missing, unless the runtime sets `disable_pause_image_pull = true`. | Provides its own pause image if it uses one. |
| Containers | Generates the OCI spec. | Runs the containers through its task service. Keeps running when no containers remain. |
| Status | Builds the pod status and, when the shim does not return an `info` key, the verbose `info` document. | Reports `SANDBOX_READY` or `SANDBOX_NOTREADY`, the timestamps, and optional shim-specific `info` keys. |
| Sandbox exit | Calls `WaitSandbox` after the start and marks the pod as not ready when it returns. | Returns from `WaitSandbox` when the sandbox stops, including when it stops on its own. |

### Cleanup

- When `CreateSandbox` fails, the shim releases everything it created. CRI tears down the pod network.
- When `CreateSandbox` or `StartSandbox` fails, the `shim` controller calls `ShutdownSandbox` and deletes the shim.
- `StopPodSandbox`: CRI stops the containers, calls `StopSandbox`, then runs the CNI teardown and removes the network
  namespace. The shim releases the namespaces, files and mounts of the sandbox in `StopSandbox`. CRI then calls
  `ShutdownSandbox`. A stopped pod can stay on the node for a long time before `RemovePodSandbox`.
- `StopSandbox` and `ShutdownSandbox` must be idempotent. Like `StopPodSandbox` and `RemovePodSandbox` in CRI, they can be
  called more than once for the same sandbox, for example to retry a failed call. A repeated call releases what is left
  and succeeds if there is nothing to release.
- CRI skips `StopSandbox` for a sandbox that it has marked as not ready. `ShutdownSandbox` releases everything that the
  sandbox still holds.
- `RemovePodSandbox`: CRI runs the stop sequence, removes the containers, then calls `ShutdownSandbox` again. The
  repeated call does not reach a shim that has exited. The container records can outlive the shim.
- Only `ShutdownSandbox` ends the shim. The shim keeps running after `TaskService.Shutdown`, which containerd calls after
  it deletes each task.
- When the shim is gone, containerd runs the [`delete`](runtime-v2.md#delete) subcommand of the shim binary to
  release the remaining resources.

## Controller Implementations

There are two `Controller` implementations today:

- `shim` — shim binaries that support the Sandbox API flow implement the
  [`SandboxService`](../api/runtime/sandbox/v1/sandbox.proto) RPCs and handle sandbox lifecycle natively.
  This is the target model that the Sandbox API was designed for.

- `podsandbox` — the pause container implementation, currently living in the CRI
  [`podsandbox/`](../internal/cri/server/podsandbox) package.

The `podsandbox` controller technically satisfies the `Controller` interface, but in practice it acts as an
in-memory implementation tightly coupled to the CRI layer. It lives there due to refactoring complexity — moving
it out cleanly is a large incremental effort that has been ongoing since the Sandbox API was first introduced in
containerd 1.7, and improves with every release.

### Pause-less runc shim

> [!NOTE]
> This shim is [experimental](../RELEASES.md#experimental-features).

`containerd-shim-sandboxed-runc-v2` implements the `SandboxService` for runc pods and runs them without a pause
container. The shim holds the namespaces and the shared files of the pod. Only a pod with `shareProcessNamespace: true`
keeps a sandbox process after setup: `containerd-sandbox-init`, the PID 1 of the shared PID namespace. See the
[contract between CRI and a sandbox shim](#contract-between-cri-and-a-sandbox-shim) for the request and
response fields.

Install `containerd-shim-sandboxed-runc-v2`, with `containerd-sandbox-init` in the same directory or in `PATH`. Select
the shim in the runtime handler:

```toml
[plugins."io.containerd.cri.v1.runtime".containerd.runtimes.runc]
  runtime_type = "io.containerd.runc.v2"
  runtime_path = "/usr/local/bin/containerd-shim-sandboxed-runc-v2"
  sandboxer = "shim"
  disable_pause_image_pull = true
```

Requirements:

- containerd running as root (rootless mode is not supported)
- cgroup v2
- Linux 5.3 or newer, and Linux 6.3 or newer for pods with a user namespace
- runc 1.2 or newer, and runc 1.4 or newer for `user.*` sysctls, which also need a pod user namespace

When the pod does not set a hostname, the shim uses the node hostname. When the pod does not set a DNS configuration, the
shim copies `/etc/resolv.conf` of the node.

The shim does not apply `config.resources` because kubelet sets the limits of the pod cgroup.

The [package documentation](../cmd/containerd-shim-sandboxed-runc-v2/sandbox/doc.go) describes the implementation.

### Minimal teaching example

- [Minimal in-memory Runtime v2 shim that also implements the Sandbox API](../core/runtime/v2/example/sandbox/)

## Status

The Sandbox API was first introduced in containerd 1.7 as an experimental API and was promoted to stable in 2.0.
It is still evolving; ongoing work can be tracked in
[#9431](https://github.com/containerd/containerd/issues/9431).