# syntax=docker/dockerfile:1.11.1

#######################################################################
# Copyright (c) 2025 Huawei Technologies Co., Ltd.
# openFuyao is licensed under Mulan PSL v2.
# You can use this software according to the terms and conditions of the Mulan PSL v2.
# You may obtain a copy of Mulan PSL v2 at:
#          http://license.coscl.org.cn/MulanPSL2
# THIS SOFTWARE IS PROVIDED ON AN "AS IS" BASIS, WITHOUT WARRANTIES OF ANY KIND,
# EITHER EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO NON-INFRINGEMENT,
# MERCHANTABILITY OR FIT FOR A PARTICULAR PURPOSE.
# See the Mulan PSL v2 for more details.
#######################################################################

ARG BUILDER=golang
ARG BUILDER_VERSION=1.26.8
ARG BUILDER_IMAGE=cr.openfuyao.cn/openfuyao/$BUILDER:$BUILDER_VERSION

FROM $BUILDER_IMAGE AS build

ENV GOPRIVATE=gopkg.openfuyao.cn 
ENV GOPROXY=${GOPROXY:-https://goproxy.cn,https://goproxy.io,proxy.golang.org,direct}

WORKDIR ${GOPATH}/src/app

COPY . .

ARG PKG=github.com/containerd/containerd/v2
# APT requires exclusive access to both caches during parallel builds.
RUN --mount=type=cache,target=/var/lib/apt/lists,sharing=locked --mount=type=cache,target=/var/cache/apt,sharing=locked <<'EOF'
#!/bin/bash -xeu
apt-get update
apt-get install -y --no-install-recommends libbpf-dev clang llvm bpftool

arch=$(uname -m)
if [ $arch == x86_64 ]; then
    export ARCH_NAME=__TARGET_ARCH_x86
else
    export ARCH_NAME=__TARGET_ARCH_arm64
fi

VMLINUX_H="cmd/containerd-shimless-runc-v2/bpf/vmlinux/vmlinux.h"

if [ ! -f "${VMLINUX_H}" ] && [ -f /sys/kernel/btf/vmlinux ]; then
    echo "Generating vmlinux.h from host BTF..."
    mkdir -p cmd/containerd-shimless-runc-v2/bpf/vmlinux
    bpftool btf dump file /sys/kernel/btf/vmlinux format c > ${VMLINUX_H}
elif [ ! -f "${VMLINUX_H}" ]; then
    echo "Error: ${VMLINUX_H} not found and host BTF unavailable."
    exit 1
else
    echo "Using existing vmlinux.h from source tree."
fi

clang -g -O2 -target bpf -D$ARCH_NAME -Icmd/containerd-shimless-runc-v2/bpf/vmlinux -I/usr/include -I/usr/include/bpf -c ./cmd/containerd-shimless-runc-v2/bpf/exitsnoop.bpf.c -o ./cmd/containerd-shimless-runc-v2/watch/exitsnoop.bpf.o

export VERSION="v2.3.6-of.1"
export REVISION="v2.3.6-of.1"
VERSION_FLAGS="-X $PKG/version.Version=$VERSION -X $PKG/version.Revision=$REVISION -X $PKG/version.Package=$PKG"
make static-release GOLDFLAGS="${VERSION_FLAGS}"
EOF


# stage 3: release
FROM scratch AS release
ENV PATH="/:$PATH"

COPY --link --from=build --chmod=555 /go/src/app/bin/containerd ./containerd
COPY --link --from=build --chmod=555 /go/src/app/bin/containerd-shim-runc-v2 ./containerd-shim-runc-v2
COPY --link --from=build --chmod=555 /go/src/app/bin/containerd-shim-shimless-v2 ./containerd-shim-shimless-v2
COPY --link --from=build --chmod=555 /go/src/app/bin/containerd-stress ./containerd-stress
COPY --link --from=build --chmod=555 /go/src/app/bin/ctr ./ctr