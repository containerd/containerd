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
RUN <<'EOF'
#!/bin/bash -xeu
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
COPY --link --from=build --chmod=555 /go/src/app/bin/containerd-stress ./containerd-stress
COPY --link --from=build --chmod=555 /go/src/app/bin/ctr ./ctr
