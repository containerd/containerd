# OF 特性 E2E：shimless 运行时（D2）

## 特性说明

containerd shimless 运行时：使用 `shimless` runtime handler 创建的容器不再由
每容器一个的 containerd-shim 进程管理，而是由 **daemon 内置的 task 服务插件**
直接管理（进程经重挂由 init 托管），消除每容器一个 shim 的开销。

- 实现位置：`cmd/containerd-shimless-runc-v2/`（manager/task 服务插件，经
  `cmd/containerd/builtins/builtins.go` 注册进 daemon；bpf exitsnoop 捕获容器退出事件）
- 二进制：`containerd-shim-shimless-v2`（随 static-release 构建产出）
- runtime 类型：`io.containerd.shimless.v2`
- 特性来源：openFuyao 定制，见 MR !21（feat: shimless 实现）

## 用例覆盖

| 用例 | 文件 | 断言 |
|---|---|---|
| `TestShimlessRuntimeLifecycle` | `shimless_runtime_linux_test.go` | ① shimless handler 的 sandbox/容器完整 CRI 生命周期（创建/启动/运行态/停止/删除，删除后状态查询返回 NotFound）；② 容器 cgroup 内**所有进程**的祖先链中不存在任何 `containerd-shim*` 进程，且容器 init 进程直接重挂到 PID 1；③ 对照组：同路径创建的 runc 容器祖先链中**必须存在** `containerd-shim-runc-v2`（证明断言有效） |

覆盖 E-D2-01（生命周期）、E-D2-02（无 shim 进程）、E-D2-03（部署前提：用例能创建
shimless sandbox 即证明 daemon 已加载 `io.containerd.shimless.v2` 插件——否则
RunPodSandbox 直接报 `unexpected protocol`）。

## 前置条件

被测 daemon（`--cri-endpoint` 指向，默认 `unix:///run/containerd/containerd.sock`）需具备：

1. **shimless runtime 配置**（containerd config）：

   ```toml
   [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.shimless]
     runtime_type = 'io.containerd.shimless.v2'
     runtime_path = '/usr/local/bin/containerd-shim-shimless-v2'
   ```

   注意：**不能携带 `options` 段**（会触发 `unexpected options type *runtimeoptions.Options`）；
   `runtime_type` 必须是 `io.containerd.shimless.v2`（不是 README 旧示例的 runc.v2）。

2. **MEMLOCK**：daemon 的 systemd 单元需 `LimitMEMLOCK=infinity`（bpf map 创建受
   内核 memlock 限制，缺失时插件加载失败）。BTF 需存在（`/sys/kernel/btf/vmlinux`）。

3. **pause 镜像**：`registry.k8s.io/pause:3.10.2` 已存在或可拉取（离线环境预先导入）。

## 运行方式

```bash
# 连接默认端点的 daemon（仓根执行；go >= 1.26.8）
go test ./integration -run TestShimlessRuntimeLifecycle -v -count=1

# 指定被测 daemon
go test ./integration -run TestShimlessRuntimeLifecycle --cri-endpoint unix:///path/to/containerd.sock

# 或经 make 目标（会自起测试专用 daemon，需为其准备上述前置配置）
make cri-integration FOCUS=TestShimlessRuntimeLifecycle
```

## 参考结果

- 本地实测（v2.3.6-of.1，openEuler 22.03 / 内核 5.10 / cgroup v1）：0.27s 通过，
  `-count=3` 连续通过
- 进程树实测：shimless 容器 init 进程 PPid=1；对照组 runc 容器父进程为
  `containerd-shim-runc-v2`

## 注意事项

- sandbox 使用 host 网络模式（`WithHostNetwork`）绕过 CNI——断言只关心进程树与
  生命周期，且 calico 等 k8s CNI 要求 namespace 真实存在，测试自造的随机
  namespace 无法满足
- 进程定位通过扫描 `/proc/*/cgroup` 匹配容器 ID 实现，不依赖 CRI 状态上报：
  已知 shimless 容器的 `ContainerStatus.pid` 不填充（真实 PID 在 Info 中），
  该一致性缺口另见验证报告发现 #3
- 用例对被测环境做的是**强断言**（shimless runtime 缺失时直接失败而非跳过），
  以暴露部署配置回退
