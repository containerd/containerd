# Chaos tests

Run the CRI chaos test locally in an isolated privileged container without polluting the host.
You need Linux with cgroup v2 and a rootful Docker daemon with Buildx and BuildKit.

From the repository root, run:

```sh
contrib/chaos/test.sh
```

The script builds `containerd`, the failpoint binaries (`containerd-shim-runc-fp-v1`, `cni-bridge-fp`),
and the `integration/chaos` test binary inside a systemd-based Docker image, then runs `TestChaos`
inside a private cgroup namespace (`--cgroupns=private`) with an isolated `/tmp` volume.

On exit, the container and its anonymous volumes are removed. Test logs (`test.log`) and test
artifacts (`containerd.log`, `events.jsonl`, and `trace.json` for Perfetto UI) are saved to a
temporary host directory whose path is printed at exit.

The default Go test timeout is `20m`. Override it with `TEST_TIMEOUT`, or pass extra test flags
directly:

```sh
TEST_TIMEOUT=30m contrib/chaos/test.sh -test.run=TestChaos
```

## Inspecting traces

Open `trace.json` in [Perfetto UI](https://ui.perfetto.dev) (drag and drop the file; parsing runs
locally in the browser) to view the `fault`, `observer`, `podworker-01`..`podworker-10`, `setup`,
`purge`, and `probe` tracks under `chaos`. Search (`/`) for a leaked sandbox or container ID to
inspect its CRI calls, injected failpoints, errors, and overlapping faults.
