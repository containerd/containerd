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

#
# Runs critest against containerd (running as a systemd unit) inside a
# virtual machine provisioned with provision.sh. SANDBOXER=shim runs it
# through containerd-shim-sandboxed-runc-v2 with the shim sandboxer.
#
set -eux -o pipefail

if [[ "$(id -u)" != "0" ]]; then
	echo "must be executed as the root user" >&2
	exit 1
fi

script_dir="$(cd -- "$(dirname -- "$0")" > /dev/null 2>&1; pwd -P)"
containerd_dir="$(cd -- "${script_dir}/../.." > /dev/null 2>&1; pwd -P)"

: "${CGROUP_DRIVER:=}"
: "${REPORT_DIR:=}"
: "${SANDBOXER:=podsandbox}"

if [[ $SANDBOXER != podsandbox && $SANDBOXER != shim ]]; then
	echo "SANDBOXER must be podsandbox or shim, got: ${SANDBOXER}" >&2
	exit 1
fi

export GOPATH="${GOPATH:-/go}"
export PATH="/usr/local/go/bin:${GOPATH}/bin:/usr/local/bin:/usr/local/sbin:${PATH}"

systemctl disable --now containerd || true
rm -rf /var/lib/containerd /run/containerd

config=/etc/containerd/config.toml
cleanup() {
	local status=$?
	if [[ -f ${config}.orig ]]; then
		mv "${config}.orig" "${config}"
	fi
	journalctl -u containerd > /tmp/containerd.log
	# The log has several lines for each container that critest creates,
	# so only print it when something failed.
	if [[ $status != 0 ]]; then
		echo ::group::containerd logs
		if [[ -n "${GITHUB_ACTIONS:-}" ]]; then
			# The whole log can be too large for GitHub to show, and the
			# workflow uploads it anyway.
			echo "Last 200 lines. See containerd.log in the job's artifact for the rest."
			tail -n 200 /tmp/containerd.log
		else
			cat /tmp/containerd.log
		fi
		echo ::endgroup::
	fi
	systemctl stop containerd
}
trap cleanup EXIT

if [[ $SANDBOXER == shim ]]; then
	shim="$(type -p containerd-shim-sandboxed-runc-v2)"
	cp "${config}" "${config}.orig"
	cat >> "${config}" << EOF
[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc]
  runtime_type = "io.containerd.runc.v2"
  runtime_path = "${shim}"
  sandboxer = "shim"
  disable_pause_image_pull = true
EOF
	if [[ $CGROUP_DRIVER == "systemd" ]]; then
		cat >> "${config}" << EOF
[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc.options]
  SystemdCgroup = true
EOF
	fi
fi

selinux=$(getenforce)
if [[ $selinux == Enforcing ]]; then
	setenforce 0
fi
systemctl enable --now "${containerd_dir}/containerd.service"
if [[ $selinux == Enforcing ]]; then
	setenforce 1
fi
ctr version

skip_tests=(
	'HostIpc is true'
)
if [[ $CGROUP_DRIVER == "systemd" ]]; then
	skip_tests+=("should terminate with exitCode 137 and reason OOMKilled")
fi
skip_test_args=$(
	IFS='|'
	echo "${skip_tests[*]}"
)
ginkgo_procs="${GINKGO_NODES:-$(($(nproc) + 2))}"
critest_args=(--parallel="${ginkgo_procs}" --ginkgo.skip="${skip_test_args}")
if [[ -n $REPORT_DIR ]]; then
	mkdir -p "${REPORT_DIR}"
	critest_args+=(--report-dir="${REPORT_DIR}")
fi
critest "${critest_args[@]}"
