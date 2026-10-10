### 添加插件

```wasm
kubectl edit cm containerd-config -n kube-system
```

* 添加新的插件

  ```yaml
        [plugins."io.containerd.grpc.v1.cri".containerd.runtimes]

          [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.shimless]
            base_runtime_spec = "/etc/containerd/cri-base.json"
            cni_conf_dir = ""
            cni_max_conf_num = 0
            container_annotations = []
            pod_annotations = []
            privileged_without_host_devices = false
            runtime_engine = ""
            runtime_path = "/usr/local/bin/containerd-shimless-runc-v2"
            runtime_root = ""
            runtime_type = "io.containerd.runc.v2"

            [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.shimless.options]
              BinaryName = ""
              CriuImagePath = ""
              CriuPath = ""
              CriuWorkPath = ""
              IoGid = 0
              IoUid = 0
              NoNewKeyring = false
              NoPivotRoot = false
              Root = ""
              ShimCgroup = ""
              SystemdCgroup = true

        [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.shimless]
          base_runtime_spec = "/etc/containerd/cri-base.json"
          cni_conf_dir = ""
          cni_max_conf_num = 0
          container_annotations = []
          pod_annotations = []
          privileged_without_host_devices = false
          runtime_engine = ""
          runtime_path = "/usr/local/bin/containerd-shimless-runc-v2"
          runtime_root = ""
          runtime_type = "io.containerd.runc.v2"

          [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.shimless.options]
            BinaryName = ""
            CriuImagePath = ""
            CriuPath = ""
            CriuWorkPath = ""
            IoGid = 0
            IoUid = 0
            NoNewKeyring = false
            NoPivotRoot = false
            Root = ""
            ShimCgroup = ""
            SystemdCgroup = true

  ```

#### 多shim，使用指定shim

创建RuntimeClass

```wasm
kind: RuntimeClass
apiVersion: node.k8s.io/v1
metadata:
    name: shimless # equivalent to 'legacy' for now
handler: shimless
```

创建测试POD

```wasm
apiVersion: v1
kind: Pod
metadata:
  name: test-pod
  namespace: manager
spec:
  runtimeClassName: shimless
  terminationGracePeriodSeconds: 1
  containers:
  - args:
    - '30000'
    command:
    - /usr/bin/sleep
    image: registry.caas.local/default/sop_base_image-x86_64:25.150.1990
    name: test-pod
    volumeMounts:
    - mountPath: /opt/test
      name: test
  volumes:
  - hostPath:
      path: /opt/test-pod
    name: test
```
