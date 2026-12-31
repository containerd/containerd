# OCI seccomp profiles

The CRI image service supports the alpha OCI seccomp profile flow from
[KEP-6061](https://github.com/kubernetes/enhancements/tree/master/keps/sig-node/6061-oci-artifact-security-profiles)
as defined by the [Kubernetes v1.38 CRI](https://github.com/kubernetes/kubernetes/blob/v1.38.0/staging/src/k8s.io/cri-api/pkg/apis/runtime/v1/api.proto).
`Status.features.seccomp_profile_oci` reports support on Linux when seccomp is enabled. OCI AppArmor
profiles are not supported.

Pull a digest-pinned reference using `PullSecurityProfile`, with `profile_kind`
set to `Seccomp`. Registry hosts, mirrors, TLS settings, request credentials,
and configured image verifier plugins apply to the pull. The runtime handler
must be configured. An unknown handler returns `InvalidArgument` with the
`SecurityProfileInvalid` prefix so the kubelet does not retry the request.
A cached digest can satisfy a new reference without another
registry pull or credential check. Successful verifier approvals are stored per
exact reference, verifier name, and nonempty policy revision. Unchanged approvals
survive restart. A new alias, new verifier, changed revision, or unknown revision
requires verification. For external binaries, see
[profile_policy_revision](../image-verification.md) before enabling reuse.
The response reports `cached=true` only when the profile was already present
and all checks were skipped or confirmed offline. An empty verifier directory counts as
offline. External verifier programs do not report registry access, so running
one results in `cached=false` even when no artifact download was needed.
Only successful requests add references to the store.

Artifacts must be OCI image manifests with exactly one layer. The config media
type is `application/vnd.cncf.seccomp-profile.config.v1+json`, or the manifest
uses that `artifactType` with the OCI empty JSON config. The layer contains raw
OCI seccomp JSON, with no required layer media type. Documents larger than
1 MiB are rejected before decoding. The merger library's strict decoder and
artifact validator reject ambiguous JSON, notification/listener settings,
unsupported errno and argument values, incompatible rules, and profiles exceeding
the library's four artifact limits. Embedded config and layer data are used
without fetching separate blobs. The same size and digest checks apply to
embedded and downloaded content.

Profiles live under the CRI image plugin's `security-profiles` directory and
survive daemon restart. They are separate from images and snapshots and do not
appear in `ListImages`. `ListSecurityProfiles` returns their manifest digests,
stored document sizes, and every requested reference, including cached calls.
The store tracks up to 256 distinct references per manifest digest. A pull
that would add another reference returns `ResourceExhausted`; previously
recorded references remain usable.
`RemoveSecurityProfile` accepts a digest and is idempotent. Only the kubelet
controls removal; containerd does not evict profiles automatically. Removal does
not change a filter already installed in a running container.

For `RunPodSandbox` and `CreateContainer`, select `SecurityProfile.OCI` and set
`oci_ref` to the reference passed to the pull. Containerd intersects the selected
base with the stored OCI profile. An omitted base selects RuntimeDefault.
A Localhost base names an absolute path and **replaces** RuntimeDefault, so
the node administrator can select a looser or stricter base. Only the merge
result is applied. An explicitly empty `flags: []` in the merged profile is
preserved so the runtime cannot infer `SECCOMP_FILTER_FLAG_SPEC_ALLOW` from
an omitted flag list. OCI profiles on privileged containers, OCI fields on other
profile types, and invalid base fields are rejected with `InvalidArgument`.
Existing RuntimeDefault, Localhost, and Unconfined behavior is preserved.

When a merge constrains an artifact, a warning carries the message identifier
`SecurityProfileMergeConstrained`, container or sandbox name, profile reference,
base selection, and a diff.
The runtime also exports these metrics:

- `containerd_cri_sandboxed_security_profiles`: stored profile count.
- `containerd_cri_sandboxed_security_profiles_bytes`: stored document bytes.
- `containerd_cri_security_profile_constrained_merges_total`: constrained merges.

Snapshotter ImageService proxies must forward `PullSecurityProfile`,
`ListSecurityProfiles`, and `RemoveSecurityProfile`. Those external proxies need
corresponding updates. An older proxy returns `Unimplemented`, which prevents
OCI-profile workloads from starting even when the runtime reports support.

## Validation

Unit tests cover authenticated pulls, offline cache hits, storage persistence,
reference tracking, removal, separation from images, artifact validation limits,
blob integrity, signature rejection, field validation, and merge construction.
Run the affected packages with `go test`; Linux is required for the spec tests.

`FOCUS=TestSecurityProfileOCI make cri-integration` runs a local registry, pulls
and caches an artifact through CRI, applies it to both a sandbox and a container,
checks syscall denial, verifies Localhost replacement and both inputs' restrictions,
removes the artifact, and checks that the running container remains restricted.
The test process and daemon must share the temporary directory containing the
Localhost profile. The test needs a Linux daemon, runc, and the normal CRI integration
prerequisites. Its registry must be reachable from the daemon's network namespace.
The runsc integration configuration enables `oci-seccomp` for the test daemon
because runsc otherwise ignores OCI filters. This is a shim-wide setting, not
a production default or a per-container option.
