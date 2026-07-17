module github.com/containerd/containerd/v2

go 1.27.0

// containerd, Docker/Moby, OCI, and golang.org/x packages are trusted
require (
	dario.cat/mergo v1.0.2
	github.com/AdaLogics/go-fuzz-headers v0.0.0-20240806141605-e8a1dd7889d6
	github.com/Microsoft/go-winio v0.6.4
	github.com/Microsoft/hcsshim v0.15.0
	github.com/checkpoint-restore/checkpointctl v1.7.0
	github.com/checkpoint-restore/go-criu/v7 v7.2.0
	github.com/containerd/btrfs/v2 v2.0.0 //gosocialcheck:trusted
	github.com/containerd/cgroups/v3 v3.1.3 //gosocialcheck:trusted
	github.com/containerd/console v1.0.5 //gosocialcheck:trusted
	github.com/containerd/containerd/api v1.12.0 //gosocialcheck:trusted
	github.com/containerd/continuity v0.5.1-0.20261030162832-8b279b01a614 //gosocialcheck:trusted
	github.com/containerd/errdefs v1.0.0 //gosocialcheck:trusted
	github.com/containerd/errdefs/pkg v0.3.0 //gosocialcheck:trusted
	github.com/containerd/fifo v1.1.0 //gosocialcheck:trusted
	github.com/containerd/go-cni v1.1.15 //gosocialcheck:trusted
	github.com/containerd/go-dmverity v0.1.0 //gosocialcheck:trusted
	github.com/containerd/go-runc v1.2.1 //gosocialcheck:trusted
	github.com/containerd/imgcrypt/v2 v2.0.3 //gosocialcheck:trusted
	github.com/containerd/log v0.2.0 //gosocialcheck:trusted
	github.com/containerd/log/otel v0.1.0 //gosocialcheck:trusted
	github.com/containerd/nri v0.12.5 //gosocialcheck:trusted
	github.com/containerd/otelttrpc v0.1.0 //gosocialcheck:trusted
	github.com/containerd/platforms v1.0.0-rc.5 //gosocialcheck:trusted
	github.com/containerd/plugin v1.1.0 //gosocialcheck:trusted
	github.com/containerd/ttrpc v1.2.10 //gosocialcheck:trusted
	github.com/containerd/typeurl/v2 v2.3.0 //gosocialcheck:trusted
	github.com/containerd/zfs/v2 v2.0.0 //gosocialcheck:trusted
	github.com/containernetworking/cni v1.3.1
	github.com/containernetworking/plugins v1.10.0
	github.com/coreos/go-systemd/v22 v22.7.0
	github.com/distribution/reference v0.6.0
	github.com/docker/go-events v0.1.0 //gosocialcheck:trusted
	github.com/docker/go-metrics v0.1.0 //gosocialcheck:trusted
	github.com/docker/go-units v0.5.0 //gosocialcheck:trusted
	github.com/erofs/go-erofs v0.3.3-0.20261101155608-4c135619312a
	github.com/fsnotify/fsnotify v1.10.1
	github.com/google/certtostore v1.0.7
	github.com/google/go-cmp v0.7.0
	github.com/google/uuid v1.6.0
	github.com/grpc-ecosystem/go-grpc-middleware/providers/prometheus v1.1.1
	github.com/intel/goresctrl v0.13.0
	github.com/klauspost/compress v1.20.5
	github.com/mdlayher/vsock v1.4.0
	github.com/moby/locker v1.0.1 //gosocialcheck:trusted
	github.com/moby/sys/mountinfo v0.7.3 //gosocialcheck:trusted
	github.com/moby/sys/signal v0.7.1 //gosocialcheck:trusted
	github.com/moby/sys/symlink v0.3.0 //gosocialcheck:trusted
	github.com/moby/sys/user v0.5.1 //gosocialcheck:trusted
	github.com/moby/sys/userns v0.2.1 //gosocialcheck:trusted
	github.com/opencontainers/go-digest v1.0.0 //gosocialcheck:trusted
	github.com/opencontainers/image-spec v1.1.1 //gosocialcheck:trusted
	github.com/opencontainers/runtime-spec v1.3.0 //gosocialcheck:trusted
	github.com/opencontainers/selinux v1.15.1 //gosocialcheck:trusted
	github.com/pelletier/go-toml/v2 v2.4.3
	github.com/prometheus/client_golang v1.25.0
	github.com/prometheus/client_model v0.6.3
	github.com/sirupsen/logrus v1.10.2
	github.com/stretchr/testify v1.12.1
	github.com/tchap/go-patricia/v2 v2.3.3
	github.com/urfave/cli-docs/v3 v3.1.0
	github.com/urfave/cli/v3 v3.11.0
	github.com/vishvananda/netlink v1.3.1
	github.com/vishvananda/netns v0.0.5
	go.etcd.io/bbolt v1.5.0
	go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc v0.72.0
	go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp v0.72.0
	go.opentelemetry.io/contrib/propagators/envcar v0.72.0
	go.opentelemetry.io/otel v1.47.0
	go.opentelemetry.io/otel/exporters/otlp/otlptrace v1.47.0
	go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc v1.47.0
	go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp v1.47.0
	go.opentelemetry.io/otel/sdk v1.47.0
	go.opentelemetry.io/otel/trace v1.47.0
	golang.org/x/mod v0.43.0 //gosocialcheck:trusted
	golang.org/x/sync v0.25.0 //gosocialcheck:trusted
	golang.org/x/sys v0.50.0 //gosocialcheck:trusted
	golang.org/x/time v0.16.0 //gosocialcheck:trusted
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260928230214-8a89bd6388cc
	google.golang.org/grpc v1.85.0
	google.golang.org/protobuf v1.36.12
	k8s.io/apimachinery v0.38.0-beta.0
	k8s.io/client-go v0.38.0-beta.0
	k8s.io/cri-api v0.38.0-beta.0
	k8s.io/cri-client v0.38.0-beta.0
	k8s.io/cri-streaming v0.38.0-beta.0
	k8s.io/klog/v2 v2.140.0
	k8s.io/streaming v0.38.0-beta.0
	tags.cncf.io/container-device-interface v1.1.2
)

require (
	cyphar.com/go-pathrs v0.2.5 // indirect
	github.com/ProtonMail/go-crypto v1.4.1 // indirect
	github.com/StackExchange/wmi v1.2.1 // indirect
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/cenkalti/backoff/v5 v5.0.3 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/cilium/ebpf v0.22.0 // indirect
	github.com/cloudflare/circl v1.6.3 // indirect
	github.com/containers/ocicrypt v1.3.2 // indirect
	github.com/cpuguy83/go-md2man/v2 v2.0.7 // indirect
	github.com/cyphar/filepath-securejoin v0.7.0 // indirect
	github.com/davecgh/go-spew v1.1.2-0.20180830191138-d8f796af33cc // indirect
	github.com/emicklei/go-restful/v3 v3.14.0 // indirect
	github.com/felixge/httpsnoop v1.1.0 // indirect
	github.com/fxamacker/cbor/v2 v2.9.4 // indirect
	github.com/go-jose/go-jose/v4 v4.1.7 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/go-ole/go-ole v1.3.0 // indirect
	github.com/godbus/dbus/v5 v5.2.4 // indirect
	github.com/google/deck v1.1.0 // indirect
	github.com/gorilla/websocket v1.5.4-0.20250319132907-e064f32e3674 // indirect
	github.com/grpc-ecosystem/go-grpc-middleware/v2 v2.1.0 // indirect
	github.com/grpc-ecosystem/grpc-gateway/v2 v2.30.0 // indirect
	github.com/knqyf263/go-plugin v0.9.0 // indirect
	github.com/mdlayher/socket v0.8.0 // indirect
	github.com/miekg/pkcs11 v1.1.2 // indirect
	github.com/mistifyio/go-zfs/v3 v3.0.1 // indirect
	//gosocialcheck:trusted
	github.com/moby/spdystream v0.5.1 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/pandatix/go-abnf v0.5.5 // indirect
	github.com/petermattis/goid v0.0.0-20240813172612-4fcff4a6cae7 // indirect
	github.com/pkg/errors v0.9.1 // indirect
	github.com/prometheus/common v0.73.1 // indirect
	github.com/prometheus/procfs v0.22.0 // indirect
	github.com/russross/blackfriday/v2 v2.1.0 // indirect
	github.com/sasha-s/go-deadlock v0.3.5 // indirect
	github.com/smallstep/pkcs7 v0.2.1 // indirect
	github.com/stefanberger/go-pkcs11uri v0.0.0-20230803200340-78284954bff6 // indirect
	github.com/tetratelabs/wazero v1.11.0 // indirect
	github.com/x448/float16 v0.8.4 // indirect
	go.opentelemetry.io/auto/sdk v1.2.1 // indirect
	go.opentelemetry.io/otel/log v1.47.0 // indirect
	go.opentelemetry.io/otel/metric v1.47.0 // indirect
	go.opentelemetry.io/proto/otlp v1.11.0 // indirect
	go.yaml.in/yaml/v2 v2.4.4 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	//gosocialcheck:trusted
	golang.org/x/crypto v0.58.0 // indirect
	//gosocialcheck:trusted
	golang.org/x/net v0.62.0 // indirect
	//gosocialcheck:trusted
	golang.org/x/oauth2 v0.37.0 // indirect
	//gosocialcheck:trusted
	golang.org/x/term v0.47.0 // indirect
	//gosocialcheck:trusted
	golang.org/x/text v0.43.0 // indirect
	google.golang.org/genproto/googleapis/api v0.0.0-20260928230214-8a89bd6388cc // indirect
	gopkg.in/inf.v0 v0.9.1 // indirect
	k8s.io/api v0.38.0-beta.0 // indirect
	k8s.io/component-base v0.38.0-beta.0 // indirect
	k8s.io/utils v0.0.0-20260626114624-be93311217bd // indirect
	sigs.k8s.io/json v0.0.0-20250730193827-2d320260d730 // indirect
	sigs.k8s.io/randfill v1.0.0 // indirect
	sigs.k8s.io/structured-merge-diff/v7 v7.0.1 // indirect
	sigs.k8s.io/yaml v1.6.0 // indirect
	tags.cncf.io/container-device-interface/specs-go v1.1.1 // indirect
)

replace github.com/containerd/containerd/api => ./api

replace k8s.io/cri-api => github.com/checkpoint-restore/kubernetes/staging/src/k8s.io/cri-api v0.0.0-20261123164603-3a3fccd78abc

replace k8s.io/cri-client => github.com/checkpoint-restore/kubernetes/staging/src/k8s.io/cri-client v0.0.0-20261123164603-3a3fccd78abc
