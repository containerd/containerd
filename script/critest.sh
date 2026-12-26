#!/usr/bin/env bash

#   Copyright The containerd Authors.

#   Licensed under the Apache License, Version 2.0 (the "License");
#   you may not use this file except in compliance with the License.
#   You may obtain a copy of the License at

#       http://www.apache.org/licenses/LICENSE-2.0

#   Unless required by applicable law or agreed to in writing, software
#   distributed under the License is distributed on an "AS IS" BASIS,
#   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
#   See the License for the specific language governing permissions and
#   limitations under the License.

set -eu -o pipefail

report_dir=$1

mkdir -p $report_dir

function traverse_path() {
    local path=$1
    cd "$path"
    sudo chmod go+rx "$PWD"

    while [ $PWD != "/" ]; do
	sudo chmod go+x "$PWD/../"
	cd ..
    done
}

BDIR="$(mktemp -d -p $PWD)"
# runc needs to traverse (+x) the directories in the path to the rootfs. This is important when we
# create a user namespace, as the final stage of the runc initialization is not as root on the host.
# While containerd creates the directories with the right permissions, the right group (so only the
# hostGID has access, etc.), those directories live below $BDIR. So, to make sure runc can traverse
# the directories, let's fix the dirs from $BDIR up, as the ones below are managed by containerd
# that does the right thing.
traverse_path "$BDIR"

containerd_pid=""

function stop_pid() {
    local pid=$1
    local state=""
    kill "${pid}" 2>/dev/null || true
    for _ in $(seq 1 50); do
        state="$(awk -F') ' '{split($2, a, " "); print a[1]}' "/proc/${pid}/stat" 2>/dev/null || true)"
        if [[ -z "${state}" || "${state}" == "Z" ]]; then
            break
        fi
        sleep 0.1
    done
    if [[ -n "${state}" && "${state}" != "Z" ]]; then
        kill -9 "${pid}" 2>/dev/null || true
    fi
    wait "${pid}" 2>/dev/null || true
}

function cleanup() {
    local status=$?
    if [[ -n "${containerd_pid}" ]] && kill -0 "${containerd_pid}" 2>/dev/null; then
        # Stop and remove any leftover sandboxes while containerd is still up.
        if [[ -S "${BDIR}/c.sock" ]]; then
            timeout 30 crictl --runtime-endpoint "unix://${BDIR}/c.sock" rmp -fa >/dev/null 2>&1 || true
        fi
        stop_pid "${containerd_pid}"
    fi
    # Stop any shims still attached to this test containerd socket.
    local shim_pid
    while IFS= read -r shim_pid; do
        [[ -n "${shim_pid}" ]] || continue
        stop_pid "${shim_pid}"
    done < <(ps -eo pid=,args= | awk -v self="$$" -v pat="-address ${BDIR}/c.sock" '$1 != self && $2 !~ /^(awk|ps)$/ && index($0, pat) > 0 { print $1 }')
    if [[ $status -ne 0 ]] && [[ -f "$report_dir/containerd.log" ]]; then
        echo ::group::containerd logs
        if [[ -n "${GITHUB_ACTIONS:-}" ]]; then
            # The whole log can be too large for GitHub to show, and the
            # workflows upload the report directory anyway.
            echo "Last 200 lines. See containerd.log in the job's artifact for the rest."
            tail -n 200 "$report_dir/containerd.log"
        else
            cat "$report_dir/containerd.log"
        fi
        echo ::endgroup::
    fi
    if [[ -d "${BDIR}" ]]; then
        # Unmount any leftover mounts under BDIR (deepest first, preserving stacked mounts).
        local bdir_real unmount_failed=0
        bdir_real="$(readlink -f "${BDIR}")"
        while IFS= read -r target; do
            [[ -n "${target}" ]] || continue
            if ! umount "${target}" 2>/dev/null && ! umount -l "${target}" 2>/dev/null; then
                if awk -v t="${target}" '$5 == t { found = 1 } END { exit !found }' /proc/self/mountinfo; then
                    echo "failed to unmount ${target}; skipping removal of ${BDIR}" >&2
                    unmount_failed=1
                fi
            fi
        done < <(awk -v prefix="${bdir_real}/" 'index($5, prefix) == 1 { print $5 }' /proc/self/mountinfo | sort -r)
        if [[ "${unmount_failed}" -eq 0 ]]; then
            rm --one-file-system -rf "${BDIR}"
        fi
    fi
}
trap cleanup EXIT

mkdir -p ${BDIR}/{root,state}

# SANDBOXER is the sandbox controller of the runtime handler: "podsandbox"
# (the pause container, the default) or "shim" (the Sandbox API of the shim,
# which needs no pause image).
SANDBOXER="${SANDBOXER:-podsandbox}"
SANDBOX_CONFIG="sandboxer = \"${SANDBOXER}\""
if [ "${SANDBOXER}" = "shim" ]; then
  SANDBOX_CONFIG="${SANDBOX_CONFIG}
disable_pause_image_pull = true"
fi

containerd_config="${CONTAINERD_CONFIG_FILE:-${BDIR}/config.toml}"
if [[ -z "${CONTAINERD_CONFIG_FILE:-}" ]]; then
  cat > "${containerd_config}" <<EOF
version = 2
[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc]
runtime_type = "${TEST_RUNTIME}"
runtime_path = "${TEST_RUNTIME_PATH:-}"
${SANDBOX_CONFIG}
[plugins."io.containerd.snapshotter.v1.overlayfs"]
# slow_chown is needed to avoid an error with kernel < 5.19:
# > "snapshotter \"overlayfs\" doesn't support idmap mounts on this host,
# > configure \`slow_chown\` to allow a slower and expensive fallback"
# https://github.com/containerd/containerd/pull/9920#issuecomment-1978901454
# This is safely ignored for kernel >= 5.19.
slow_chown = true
EOF

  if [ ! -z "$CGROUP_DRIVER" ] && [ "$CGROUP_DRIVER" = "systemd" ];then
    cat >> "${containerd_config}" <<EOF
[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc.options]
   SystemdCgroup = true
EOF
  fi
elif [[ ! -f "${containerd_config}" ]]; then
  echo "containerd config ${containerd_config} does not exist" >&2
  exit 1
fi

GINKGO_SKIP_TEST=()
if [ -n "${SKIP_TEST:-}" ]; then
  GINKGO_SKIP_TEST+=("--ginkgo.skip" "$SKIP_TEST")

fi

# With the systemd cgroup driver, the container runtime uses a scope unit to
# manage the cgroup path. According to the scope unit documentation:
#
#   Unlike service units, scope units have no “main” process: all processes in
#   the scope are equivalent. The lifecycle of a scope unit is therefore not
#   bound to a specific process, but to the existence of at least one process in
#   the scope. As a result, individual process exit statuses are not relevant to
#   the scope unit’s failure state.
#
# We cannot rely on CollectMode=inactive-or-failed to preserve the cgroup path.
# So there is a race condition between containerd and systemd garbage collection.
# If systemd GC removes the scope unit’s cgroup before containerd reads it,
# containerd loses the opportunity to inspect the cgroup and determine the OOM status.
#
# So we disable the OOMKilled testcase.
#
# FIXME(fuweid):
#
# In theory, this could be mitigated by inspecting the unit logs (e.g.
# `journalctl -u XXX.scope`) and searching for the "OOMKilled" keyword.
# However, this approach depends on journalctl and systemd logging behavior,
# so it should be avoided.
#
# Example journal output:
#
#   Dec 22 01:24:58 devbox systemd[1]: Started /usr/bin/bash -c dd if=/dev/zero of=/dev/null bs=20M.
#   Dec 22 01:24:58 devbox systemd[1]: XXX.service: A process of this unit has been killed by the OOM killer.
#   Dec 22 01:24:58 devbox systemd[1]: XXX.service: Main process exited, code=killed, status=9/KILL
#   Dec 22 01:24:58 devbox systemd[1]: XXX.service: Failed with result 'oom-kill'.
#
# Ref: https://www.freedesktop.org/software/systemd/man/latest/systemd.scope.html
if [ ! -z "$CGROUP_DRIVER" ] && [ "$CGROUP_DRIVER" = "systemd" ];then
  GINKGO_SKIP_TEST+=("--ginkgo.skip" "should terminate with exitCode 137 and reason OOMKilled")
fi

GINKGO_FOCUS_TEST=()
if [ -n "${FOCUS_TEST:-}" ]; then
  GINKGO_FOCUS_TEST+=("--ginkgo.focus" "$FOCUS_TEST")
fi

ls /etc/cni/net.d

/usr/local/bin/containerd \
    -a ${BDIR}/c.sock \
    --config "${containerd_config}" \
    --root ${BDIR}/root \
    --state ${BDIR}/state \
    --log-level debug &> "$report_dir/containerd.log" &
containerd_pid=$!

# Make sure containerd is ready before calling critest.
for i in $(seq 1 10); do
    crictl --runtime-endpoint ${BDIR}/c.sock info 2>/dev/null && break
    if [[ "${i}" -eq 10 ]]; then
        echo "containerd did not become ready after 10 seconds" >&2
        exit 1
    fi
    sleep 1
done

ginkgo_procs="${GINKGO_NODES:-8}"

critest --report-dir "$report_dir" --runtime-endpoint=unix:///${BDIR}/c.sock --parallel="${ginkgo_procs}" "${GINKGO_SKIP_TEST[@]}" "${GINKGO_FOCUS_TEST[@]}" ${EXTRA_CRITEST_OPTIONS:-}
