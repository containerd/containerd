#!/bin/bash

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

set -o errexit
set -o nounset
set -o pipefail

basedir="$(dirname "${BASH_SOURCE[0]}")"
source "${basedir}/utils.sh"

trap test_teardown EXIT

ROOT="$( cd "${basedir}" && pwd )"/../..
cd "${ROOT}"
ROOT="$(pwd)"

# FOCUS focuses the test to run.
FOCUS=${FOCUS:-""}
# SKIP leaves out the tests matching the pattern.
SKIP=${SKIP:-""}
# REPORT_DIR is the directory to store test logs.
if [ $IS_WINDOWS -eq 0 ]; then
  REPORT_DIR=${REPORT_DIR:-"/tmp/test-integration"}
else
  REPORT_DIR=${REPORT_DIR:-"C:/Windows/Temp/test-integration"}
fi
# RUNTIME is the runtime handler to use in the test.
RUNTIME=${RUNTIME:-""}
# RUNTIME_TYPE is the OCI runtime type for the default handler (e.g. io.containerd.runsc.v1).
# Passed to --runtime-type so that runtimeHandlerIsRunsc() detects runsc regardless of handler name.
RUNTIME_TYPE=${RUNTIME_TYPE:-""}
# SANDBOX_SHIM is the shim for the tests that start their own containerd.
SANDBOX_SHIM=""
if [ "${SANDBOXER}" = "shim" ]; then
  SANDBOX_SHIM="${CONTAINERD_RUNTIME_PATH}"
fi

mkdir -p "${REPORT_DIR}"
test_setup "${REPORT_DIR}"

# Run integration test.
CMD=""
if [ -n "${sudo}" ]; then
  CMD+="${sudo} "
fi
CMD+="env "
if [ -n "${RUNC_FLAVOR:-}" ]; then
  CMD+="RUNC_FLAVOR=${RUNC_FLAVOR} "
fi
CMD+="${PWD}/bin/cri-integration.test${EXE_SUFFIX}"

${CMD} --test.run="${FOCUS}" --test.skip="${SKIP}" --test.v \
  --cri-endpoint="${CONTAINERD_SOCK}" \
  --runtime-handler="${RUNTIME}" \
  --runtime-type="${RUNTIME_TYPE}" \
  --sandbox-shim="${SANDBOX_SHIM}" \
  --hyperv="${USE_HYPERV}" \
  --containerd-bin="${CONTAINERD_BIN}" \
  --build-dir="${ROOT}/bin" \
  --image-list="${TEST_IMAGE_LIST:-}" "@" && test_exit_code=$? || test_exit_code=$?

if [[ "$test_exit_code" -ne 0 ]]; then
  if [[ -n "${GITHUB_WORKSPACE:-}" && -e "$GITHUB_WORKSPACE" ]]; then
    mkdir -p "$GITHUB_WORKSPACE/report"
    mv "$REPORT_DIR/containerd.log" "$GITHUB_WORKSPACE/report"

    # The whole log can be too large for GitHub to show, and the workflow
    # uploads report/ anyway.
    echo ::group::containerd logs
    echo "Last 200 lines. See report/containerd.log in the job's artifact for the rest."
    tail -n 200 "$GITHUB_WORKSPACE/report/containerd.log"
    echo ::endgroup::
  else
    cat "$REPORT_DIR/containerd.log"
  fi
fi

exit ${test_exit_code}
