# /etc/containerd/config.toml 5 04/05/2022

## NAME

containerd-config.toml - configuration file for containerd

## SYNOPSIS

The **config.toml** file is a configuration file for the containerd daemon. The
file must be placed at **/etc/containerd/config.toml** or specified with the
**--config** option of **containerd** to be used by the daemon. If the file
does not exist at the appropriate location or is not provided via the
**--config** option containerd uses its default configuration settings, which
can be displayed with the **containerd config(1)** command.

## DESCRIPTION

The TOML file used to configure the containerd daemon settings has a short
list of global settings followed by a series of sections for specific areas
of daemon configuration. There is also a section for **plugins** that allows
each containerd plugin to have an area for plugin-specific configuration and
settings.

## FORMAT

**version**
: The version field in the config file specifies the config’s version. If no
version number is specified inside the config file then it is assumed to be a
version 1 config and parsed as such. Version 4 is the latest config version.
Older configs are automatically migrated on startup.

**root**
: The root directory for containerd metadata. (Default: "/var/lib/containerd")

**state**
: The state directory for containerd (Default: "/run/containerd")

**plugin_dir**
: The directory for dynamic plugins to be stored

**[grpc]** *(deprecated in version 4)*
: Section for gRPC socket listener settings. In version 4, use the server
plugins **io.containerd.server.v1.grpc** and **io.containerd.server.v1.grpc-tcp**
instead. Existing configs are migrated automatically. Contains the following
properties:

- **address** (Default: "/run/containerd/containerd.sock")
- **tcp_address**
- **tcp_tls_cert**
- **tcp_tls_key**
- **uid** (Default: 0)
- **gid** (Default: 0)
- **max_recv_message_size**
- **max_send_message_size**

**[ttrpc]** *(deprecated in version 4)*
: Section for TTRPC settings. In version 4, use the server plugin
**io.containerd.server.v1.ttrpc** instead. In prior versions, when the TTRPC
address was not explicitly set it was derived from the GRPC address
(grpcAddress + ".ttrpc") and inherited GRPC’s UID/GID. In version 4, each
server plugin is independently configured; the TTRPC plugin uses its own
defaults when its configuration block is omitted. Contains properties:

- **address** (Default: "")
- **uid** (Default: 0)
- **gid** (Default: 0)

**[debug]** *(deprecated in version 4)*
: Section to enable and configure a debug socket listener. In version 4, use the
server plugin **io.containerd.server.v1.debug** instead. Contains properties:

- **address** (Default: "") Debug endpoint does not listen by default
- **uid** (Default: 0)
- **gid** (Default: 0)
- **level** (Default: "info") sets the debug log level. Supported levels are:
  "trace", "debug", "info", "warn", "error", "fatal", "panic"
- **format** (Default: "text") sets log format. Supported formats are "text" and "json"

**[metrics]** *(deprecated in version 4)*
: Section to enable and configure a metrics listener. In version 4, use the
server plugin **io.containerd.server.v1.metrics** instead. Contains properties:

- **address** (Default: "") Metrics endpoint does not listen by default
- **grpc_histogram** (Default: false) Turn on or off gRPC histogram metrics

**disabled_plugins**
: Disabled plugins are IDs of plugins to disable. Disabled plugins won't be
initialized and started.

**required_plugins**
: Required plugins are IDs of required plugins. Containerd exits if any
required plugin doesn't exist or fails to be initialized or started.

**[plugins]**
: The plugins section contains configuration options exposed from installed plugins.
The following plugins are enabled by default and their settings are shown below.
Plugins that are not enabled by default will provide their own configuration values
documentation.

- **[plugins."io.containerd.server.v1.grpc"]** configures the main gRPC server listener (version 4):
  - **address** (Default: "/run/containerd/containerd.sock")
  - **uid** (Default: effective UID)
  - **gid** (Default: effective GID)
  - **max_recv_message_size** (Default: 16777216)
  - **max_send_message_size** (Default: 16777216)
- **[plugins."io.containerd.server.v1.grpc-tcp"]** configures the TCP gRPC server listener (version 4).
  Skipped if address is empty:
  - **address** (Default: "")
  - **tls_cert**, **tls_key**, **tls_ca**, **tls_common_name**
  - **max_recv_message_size** (Default: 16777216)
  - **max_send_message_size** (Default: 16777216)
- **[plugins."io.containerd.server.v1.ttrpc"]** configures the TTRPC server listener (version 4).
  In version 4, this plugin is configured independently from the gRPC plugin.
  If the plugin block is omitted, the TTRPC server binds to its own default
  address rather than deriving one from the gRPC address:
  - **address** (Default: "/run/containerd/containerd.sock.ttrpc")
  - **uid** (Default: effective UID)
  - **gid** (Default: effective GID)
- **[plugins."io.containerd.server.v1.debug"]** configures the debug server listener (version 4).
  Skipped if address is empty:
  - **address** (Default: "")
  - **uid** (Default: 0)
  - **gid** (Default: 0)
- **[plugins."io.containerd.server.v1.metrics"]** configures the metrics HTTP listener (version 4).
  Skipped if address is empty:
  - **address** (Default: "")
- **[plugins."io.containerd.monitor.v1.cgroups"]** has one option __no_prometheus__ (Default: **false**)
- **[plugins."io.containerd.service.v1.diff-service"]** has two options:
  - __default__, a list by default set to **["walking"]**
  - __sync_fs__ (Default: **false**) syncs the underlying filesystem to stable storage after applying each layer during image unpack. Enable it when the storage may lose acknowledged-but-unflushed writes across a power failure (common on consumer SD/eMMC flash). Note that syncfs flushes the entire filesystem containing the snapshot directory, which on busy systems may also flush unrelated dirty data.
- **[plugins."io.containerd.gc.v1.scheduler"]** has several options that perform advanced tuning for the scheduler:
  - **pause_threshold** is the maximum amount of time GC should be scheduled (Default: **0.02**),
  - **deletion_threshold** guarantees GC is scheduled after n number of deletions (Default: **0** [not triggered]),
  - **mutation_threshold** guarantees GC is scheduled after n number of database mutations (Default: **100**),
  - **schedule_delay** defines the delay after trigger event before scheduling a GC (Default **"0ms"** [immediate]),
  - **startup_delay** defines the delay after startup before scheduling a GC (Default **"100ms"**)
- **[plugins."io.containerd.runtime.v2.task"]** specifies options for configuring the runtime shim:
  - **platforms** specifies the list of supported platforms
  - **sched_core** Core scheduling is a feature that allows only trusted tasks
    to run concurrently on cpus sharing compute resources (eg: hyperthreads on
    a core). (Default: **false**)
- **[plugins."io.containerd.service.v1.tasks-service"]** has performance options:
  - **blockio_config_file** (Linux only) specifies path to blockio class definitions
    (Default: **""**). Controls I/O scheduler priority and bandwidth throttling.
    See [blockio configuration](https://github.com/intel/goresctrl/blob/main/doc/blockio.md#configuration)
    for details of the file format.
  - **rdt_config_file** (Linux only) specifies path to a configuration used for configuring
    RDT (Default: **""**). Enables support for Intel RDT, a technology
    for cache and memory bandwidth management.
    See [RDT configuration](https://github.com/intel/goresctrl/blob/main/doc/rdt.md#configuration)
    for details of the file format.
- **[plugins."io.containerd.cri.v1.runtime".containerd]** contains options for the CRI runtime plugin, and child nodes for CRI runtime options:
  - **default_runtime_name** (Default: **"runc"**) specifies the default runtime name
- **[plugins."io.containerd.cri.v1.runtime".containerd.runtimes]** one or more container runtimes, each with a unique name
- **[plugins."io.containerd.cri.v1.runtime".containerd.runtimes.<runtime>]** a runtime named `<runtime>`
- **[plugins."io.containerd.cri.v1.runtime".containerd.runtimes.<runtime>.options]** options for the named `<runtime>`, most important:
  -  **BinaryName** specifies the path to the actual runtime to be invoked by the shim, e.g. `"/usr/bin/runc"`
- **[plugins."io.containerd.cri.v1.images"]** configures the CRI image service:
  - **enforce_local_pull_destination_policy** (Default: **true**) enforces the
    destination policy on outbound registry HTTP requests for local CRI image
    pulls (when **use_local_image_pull** is **true** or when containerd falls
    back to local pull). CRI pulls through the transfer service use
    **[plugins."io.containerd.transfer.v1.local"].enforce_destination_policy**.
    Setting this to **false** selects report-only mode, which logs warnings and
    allows requests to proceed. See `docs/destination-policy.md` for
    scheme and IP address class rules, proxy handling, and error behavior.
- **[plugins."io.containerd.transfer.v1.local"]** configures the local transfer service:
  - **enforce_destination_policy** (Default: **true**) enforces the destination
    policy for daemon transfer-service operations (including CRI transfer-service
    pulls and `ctr images pull` and `ctr images push` without `--local`). Setting
    this to **false** selects report-only mode. Client-side `ctr` commands
    enforce the destination policy by default and accept
    `--disable-local-destination-policy` to turn it off. See
    `docs/destination-policy.md` for details.




**oom_score**
: The out of memory (OOM) score applied to the containerd daemon process (Default: 0)

**[cgroup]**
: Section for Linux cgroup specific settings

- **path** (Default: "") Specify a custom cgroup path for created containers

**[proxy_plugins]**
: Proxy plugins configures plugins which are communicated to over gRPC

- **type** (Default: "")
- **address** (Default: "")
- **default_timeout** (Default: "") a duration bounding each call to the plugin
  when the caller's context carries no deadline of its own, for example "30m".
  Empty leaves calls unbounded unless the caller's context carries a deadline of its own. Currently honored by snapshot proxy plugins.

**timeouts**
: Timeouts specified as a duration

<!-- [timeouts]
  "io.containerd.timeout.shim.cleanup" = "5s"
  "io.containerd.timeout.shim.load" = "5s"
  "io.containerd.timeout.shim.shutdown" = "3s"
  "io.containerd.timeout.task.state" = "2s" -->

**imports**
: Imports is a list of additional configuration files to include.
This allows to split the main configuration file and keep some sections
separately (for example vendors may keep a custom runtime configuration in a
separate file without modifying the main `config.toml`).
Import paths containing `*` are expanded as glob patterns. Patterns with no
matches are skipped. Paths without `*` are opened literally and must exist,
even when they contain `?` or brackets.
Imported files will overwrite simple fields like `int` or
`string` (if not empty) and will append `array` and `map` fields.
Imported files are also versioned, and the version can't be higher than
the main config.
If the main config does not set `imports`, it defaults to
`["/etc/containerd/conf.d/*.toml"]` (on Windows,
`%ProgramFiles%\containerd\conf.d\*.toml`), and these files are loaded even when
the main config file does not exist. Set `imports = []` to load no additional
files.

**stream_processors**

- **accepts** (Default: "[]") Accepts specific media-types
- **returns** (Default: "") Returns the media-type
- **path** (Default: "") Path or name of the binary
- **args** (Default: "[]") Args to the binary

## EXAMPLES

### Version 4 Configuration

The following is a **config.toml** example using version 4, where server
settings are configured as plugins:

```toml
version = 4

root = "/var/lib/containerd"
state = "/run/containerd"
oom_score = 0
imports = ["/etc/containerd/runtime_*.toml", "./debug.toml"]

[plugins."io.containerd.server.v1.grpc"]
  address = "/run/containerd/containerd.sock"

[plugins."io.containerd.server.v1.ttrpc"]
  address = "/run/containerd/containerd.sock.ttrpc"

[plugins."io.containerd.server.v1.debug"]
  address = "/run/containerd/debug.sock"
  level = "info"

[cgroup]
  path = ""

[plugins]
  [plugins."io.containerd.monitor.v1.cgroups"]
    no_prometheus = false
  [plugins."io.containerd.service.v1.diff-service"]
    default = ["walking"]
    sync_fs = false
  [plugins."io.containerd.gc.v1.scheduler"]
    pause_threshold = 0.02
    deletion_threshold = 0
    mutation_threshold = 100
    schedule_delay = 0
    startup_delay = "100ms"
  [plugins."io.containerd.runtime.v2.task"]
    platforms = ["linux/amd64"]
    sched_core = true
  [plugins."io.containerd.service.v1.tasks-service"]
    blockio_config_file = ""
    rdt_config_file = ""
```

### Multiple Runtimes

The following is an example partial configuration with two runtimes:

```toml
[plugins]

  [plugins."io.containerd.cri.v1.runtime"]

    [plugins."io.containerd.cri.v1.runtime".containerd]
      default_runtime_name = "runc"

      [plugins."io.containerd.cri.v1.runtime".containerd.runtimes]
        [plugins."io.containerd.cri.v1.runtime".containerd.runtimes.runc]
          privileged_without_host_devices = false
          runtime_type = "io.containerd.runc.v2"

          [plugins."io.containerd.cri.v1.runtime".containerd.runtimes.runc.options]
            BinaryName = "/usr/bin/runc"

        [plugins."io.containerd.cri.v1.runtime".containerd.runtimes.other]
          privileged_without_host_devices = false
          runtime_type = "io.containerd.runc.v2"

          [plugins."io.containerd.cri.v1.runtime".containerd.runtimes.other.options]
            BinaryName = "/usr/bin/path-to-runtime"
```

The above creates two named runtime configurations - named `runc` and `other` - and sets the default runtime to `runc`.
The above are used _solely_ for runtimes invoked via CRI. To use the non-default "other" runtime in this example,
a spec will include the runtime handler named "other" to specify the desire to use the named runtime config.
In config version 4, runtimes must be configured under the `io.containerd.cri.v1.runtime` plugin as shown above;
the legacy `io.containerd.grpc.v1.cri` path is only migrated for older config versions.

The CRI specification includes a [`runtime_handler` field](https://github.com/kubernetes/cri-api/blob/de5f1318aede866435308f39cb432618a15f104e/pkg/apis/runtime/v1/api.proto#L476), which will reference the named runtime.

It is important to note the naming convention. Runtimes are under `[plugins."io.containerd.cri.v1.runtime".containerd.runtimes]`,
with each runtime given a unique name, e.g. `[plugins."io.containerd.cri.v1.runtime".containerd.runtimes.runc]`.
In addition, each runtime can have shim-specific options under `[plugins."io.containerd.cri.v1.runtime".containerd.runtimes.<runtime>.options]`,
for example, `[plugins."io.containerd.cri.v1.runtime".containerd.runtimes.runc.options]`.

The `io.containerd.runc.v2` runtime is used to run OCI-compatible runtimes on Linux, such as runc.  In the example above, the `runtime_type`
field specifies the shim to use (`io.containerd.runc.v2`) while the `BinaryName` field is a shim-specific option which specifies the path to the
OCI runtime.

For the example configuration named "runc", the shim will launch `/usr/bin/runc` as the OCI runtime.  For the example configuration named
"other", the shim will launch `/usr/bin/path-to-runtime` instead.

## BUGS

Please file any specific issues that you encounter at
https://github.com/containerd/containerd.

## AUTHOR

Phil Estes <estesp@gmail.com>

## SEE ALSO

ctr(8), containerd-config(8), containerd(8)
