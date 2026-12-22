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
        shim-->>containerd: OK (exit only if no tasks remain)
    end
    containerd->>containerd: SandboxController.Stop
    containerd->>shim: SandboxService.StopSandbox
    shim-->>containerd: OK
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
shuts down the sandbox instance.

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

### Minimal teaching example

- [Minimal in-memory Runtime v2 shim that also implements the Sandbox API](../core/runtime/v2/example/sandbox/)

## Status

The Sandbox API was first introduced in containerd 1.7 as an experimental API and was promoted to stable in 2.0.
It is still evolving; ongoing work can be tracked in
[#9431](https://github.com/containerd/containerd/issues/9431).