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

set -euo pipefail

# Keep resources available to the EXIT trap after main returns.
report_dir=
container_id=

die() {
    echo "ERROR: $*" >&2
    exit 1
}

get_go_version() {
    local version
    # install-go has a single default for its Go version.
    version=$(grep 'default:' .github/actions/install-go/action.yml | sed 's/#.*//' |
        grep -oE '[0-9]+\.[0-9]+(\.[0-9]+)?' | head -n1) ||
        die "unable to read the Go version from .github/actions/install-go/action.yml."
    printf '%s\n' "$version"
}

check_environment() {
    local info cgroup_version security_options

    # '|' keeps an empty CgroupVersion from shifting the fields.
    info=$(docker info --format '{{.CgroupVersion}}|{{join .SecurityOptions " "}}') ||
        die "failed to query the Docker daemon."
    IFS='|' read -r cgroup_version security_options <<< "$info"

    [[ $cgroup_version == 2 ]] ||
        die "the chaos test requires cgroup v2 (detected: ${cgroup_version:-unknown})."
    [[ $security_options != *name=rootless* ]] ||
        die "the chaos test requires a rootful Docker daemon, but rootless mode is enabled."
    docker buildx version >/dev/null 2>&1 ||
        die "Docker Buildx with BuildKit is required to build the test image."
}

build_image() {
    local go_version=$1 image_id_file=$2
    docker buildx build --load --iidfile "$image_id_file" \
        --build-arg "GO_VERSION=$go_version" --file contrib/chaos/Dockerfile . ||
        die "failed to build the chaos test image."
}

cleanup() {
    local exit_code=$1 cleanup_code=0
    printf '\nChaos test finished (exit code %s).\n' "$exit_code" || cleanup_code=1
    printf 'Reports: %s\n' "$report_dir" || cleanup_code=1
    rm -f "$report_dir/image-id" || cleanup_code=1
    if [[ -n "$container_id" ]]; then
        docker rm --force --volumes "$container_id" >/dev/null 2>&1 || cleanup_code=1
    fi
    if [[ "$exit_code" -ne 0 ]]; then
        exit "$exit_code"
    fi
    exit "$cleanup_code"
}

start_container() {
    local image_id=$1 report_dir=$2
    docker run --detach --privileged --cgroupns=private \
        --tmpfs /run --tmpfs /run/lock \
        --mount "type=bind,src=$report_dir,dst=/report" \
        "$image_id" || die "failed to start the chaos test container."
}

wait_for_systemd() {
    local container_id=$1 attempt state
    for attempt in {1..30}; do
        state=$(docker exec "$container_id" systemctl is-system-running 2>/dev/null || true)
        case "$state" in running|degraded) return 0 ;; esac
        if [[ "$attempt" -eq 30 ]]; then
            docker logs "$container_id" >&2 || true
            die "systemd did not become ready after 30 attempts."
        fi
        sleep 1
    done
}

run_test() {
    local container_id=$1 test_log=$2 test_timeout=$3
    shift 3

    docker exec "$container_id" bash -euo pipefail -c '
        rc=0
        mkdir -p /tmp/artifacts
        /usr/local/bin/chaos.test -test.root -test.v -test.artifacts \
            -test.outputdir=/tmp/artifacts \
            -test.timeout="$1" "${@:2}" || rc=$?
        if [[ -d /tmp/artifacts ]]; then
            cp -a /tmp/artifacts /report/artifacts
            chown -R --reference=/report /report/artifacts
        fi
        exit "$rc"
    ' -- "$test_timeout" "$@" 2>&1 | tee "$test_log"
}

main() {
    local go_version image_id_file image_id test_timeout

    cd "$(dirname "$0")/../.." || die "failed to locate the repository root."

    check_environment
    go_version=$(get_go_version) && [[ -n $go_version ]] ||
        die "failed to detect the Go version."
    test_timeout=${TEST_TIMEOUT:-20m}

    report_dir=$(mktemp -d "${TMPDIR:-/tmp}/containerd-chaos-report.XXXXXX") ||
        die "failed to create the report directory."
    trap 'cleanup "$?"' EXIT
    trap 'die "test run interrupted."' INT TERM

    image_id_file="$report_dir/image-id"
    touch "$report_dir/test.log" || die "failed to create the test log."

    build_image "$go_version" "$image_id_file"
    image_id=$(cat "$image_id_file") || die "failed to read the test image ID."
    container_id=$(start_container "$image_id" "$report_dir")
    wait_for_systemd "$container_id"
    run_test "$container_id" "$report_dir/test.log" "$test_timeout" "$@"
}

main "$@"
