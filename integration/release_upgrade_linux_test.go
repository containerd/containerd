/*
   Copyright The containerd Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package integration

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	criruntime "k8s.io/cri-api/pkg/apis/runtime/v1"

	apitask "github.com/containerd/containerd/api/runtime/task/v3"
	shimcore "github.com/containerd/containerd/v2/core/runtime/v2"
	"github.com/containerd/containerd/v2/integration/images"
	"github.com/containerd/containerd/v2/integration/internal/daemon"
	"github.com/containerd/containerd/v2/integration/remote"
	podsandboxtypes "github.com/containerd/containerd/v2/internal/cri/server/podsandbox/types"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	shimbinary "github.com/containerd/containerd/v2/pkg/shim"
	"github.com/containerd/ttrpc"
)

// upgradeVerifyCaseFunc is used to verify the behavior after upgrade.
type upgradeVerifyCaseFunc func(*testing.T, *remote.RuntimeService, *remote.ImageService)

// beforeUpgradeHookFunc is a hook before upgrade.
type beforeUpgradeHookFunc func(*testing.T)

// setupUpgradeVerifyCase returns a list of upgradeVerifyCaseFunc.
//
// Each upgradeVerifyCaseFunc is used to verify the behavior after restarting
// with current release.
type setupUpgradeVerifyCase func(*testing.T, int, *remote.RuntimeService, *remote.ImageService) ([]upgradeVerifyCaseFunc, beforeUpgradeHookFunc)

// TODO: Support Windows
func TestUpgrade(t *testing.T) {
	for _, version := range []string{"2.3", "2.4"} {
		t.Run(version, func(t *testing.T) {
			previousReleaseBinDir := t.TempDir()
			downloadPreviousLatestReleaseBinary(t, version, previousReleaseBinDir)
			t.Run("recover", runUpgradeTestCase(previousReleaseBinDir, shouldRecoverAllThePodsAfterUpgrade))
			t.Run("exec", runUpgradeTestCase(previousReleaseBinDir, execToExistingContainer))
			t.Run("manipulate", runUpgradeTestCase(previousReleaseBinDir, shouldManipulateContainersInPodAfterUpgrade))

			t.Run("recover-images", runUpgradeTestCase(previousReleaseBinDir, shouldRecoverExistingImages))
			t.Run("metrics", runUpgradeTestCase(previousReleaseBinDir, shouldParseMetricDataCorrectly))

			t.Run("kill-shim-before-delete-task",
				runUpgradeTestCase(previousReleaseBinDir,
					shouldHandleShimExitStatusAfterUpgrade(previousReleaseBinDir, version)))
		})
	}
}

func runUpgradeTestCase(
	previousReleaseBinDir string,
	setupUpgradeVerifyCase func(*testing.T, int, *remote.RuntimeService, *remote.ImageService) ([]upgradeVerifyCaseFunc, beforeUpgradeHookFunc),
) func(t *testing.T) {
	return func(t *testing.T) {
		// NOTE: Using t.TempDir() here is to ensure there are no leaky
		// mountpoint after test completed.
		workDir := t.TempDir()
		const taskVersion = 3

		t.Log("Starting the previous release's containerd")
		ctrd := daemon.Run(t, daemon.Config{
			Dir:        workDir,
			Binary:     filepath.Join(previousReleaseBinDir, "bin", "containerd"),
			ConfigTOML: previousReleaseCtrdConfig(previousReleaseBinDir),
		}, daemon.CRIReady)

		needToCleanup := true
		t.Cleanup(func() {
			if t.Failed() && needToCleanup {
				t.Logf("Try to cleanup leaky pods")
				cleanupPods(t, newCRIRuntimeService(t, ctrd.Address()))
			}
		})

		t.Log("Prepare pods for current release")
		upgradeCaseFuncs, hookFunc := setupUpgradeVerifyCase(t, taskVersion,
			newCRIRuntimeService(t, ctrd.Address()), newCRIImageService(t, ctrd.Address()))
		needToCleanup = false

		t.Log("Gracefully stop previous release's containerd process")
		require.NoError(t, stopCtrd(ctrd))

		if hookFunc != nil {
			t.Log("Run hook before upgrade")
			hookFunc(t)
		}

		// Use new empty configuration so that we could use new shim
		// binary to cleanup resources created by old shim binary.
		t.Log("Starting the current release's containerd with default config")
		ctrd.Update(func(cfg *daemon.Config) {
			cfg.Binary = "containerd"
			cfg.ConfigTOML = nil
		})
		require.NoError(t, startCtrd(ctrd))
		t.Cleanup(func() {
			t.Log("Cleanup all the pods")
			cleanupPods(t, newCRIRuntimeService(t, ctrd.Address()))
		})

		for idx, upgradeCaseFunc := range upgradeCaseFuncs {
			t.Logf("Verifing upgrade case %d", idx+1)
			upgradeCaseFunc(t, newCRIRuntimeService(t, ctrd.Address()), newCRIImageService(t, ctrd.Address()))

			if idx == len(upgradeCaseFuncs)-1 {
				break
			}

			t.Log("Gracefully restarting containerd process")
			require.NoError(t, stopCtrd(ctrd))
			require.NoError(t, startCtrd(ctrd))
		}
	}
}

func shouldRecoverAllThePodsAfterUpgrade(t *testing.T, taskVersion int,
	rSvc *remote.RuntimeService, iSvc *remote.ImageService) ([]upgradeVerifyCaseFunc, beforeUpgradeHookFunc) {

	var busyboxImage = images.Get(images.BusyBox)

	pullImagesByCRI(t, iSvc, busyboxImage)

	firstPodCtx := newPodTCtx(t, rSvc, "running-pod", "sandbox")

	cn1InFirstPod := firstPodCtx.createContainer("running", busyboxImage,
		criruntime.ContainerState_CONTAINER_RUNNING,
		WithCommand("sleep", "1d"))

	cn2InFirstPod := firstPodCtx.createContainer("created", busyboxImage,
		criruntime.ContainerState_CONTAINER_CREATED)

	cn3InFirstPod := firstPodCtx.createContainer("stopped", busyboxImage,
		criruntime.ContainerState_CONTAINER_EXITED,
		WithCommand("sleep", "1d"),
	)

	secondPodCtx := newPodTCtx(t, rSvc, "stopped-pod", "sandbox")
	secondPodCtx.stop(false)

	thirdPodCtx := newPodTCtx(t, rSvc, "kill-before-upgrade", "failpoint")
	thirdPodCtx.createContainer("sorry", busyboxImage,
		criruntime.ContainerState_CONTAINER_RUNNING,
		WithCommand("sleep", "3d"))

	// TODO: Need to pass in task version
	thirdPodShimPid := int(thirdPodCtx.shimPid(taskVersion))

	resources := &criruntime.LinuxContainerResources{CpuShares: 512}
	require.NoError(t, rSvc.UpdatePodSandboxResources(firstPodCtx.id, nil, resources))

	before, err := rSvc.ListPodSandbox(nil)
	require.NoError(t, err)
	createdAt := make(map[string]int64, len(before))
	for _, pod := range before {
		require.Positive(t, pod.CreatedAt)
		createdAt[pod.Id] = pod.CreatedAt
	}

	hookFunc := func(t *testing.T) {
		// Kill the shim after stop previous containerd process
		syscall.Kill(thirdPodShimPid, syscall.SIGKILL)
	}

	verifyFunc := func(t *testing.T, rSvc *remote.RuntimeService, _ *remote.ImageService) {
		t.Log("List Pods")

		pods, err := rSvc.ListPodSandbox(nil)
		require.NoError(t, err)
		require.Len(t, pods, 3)

		for _, pod := range pods {
			t.Logf("Checking pod %s", pod.Id)
			resp, err := rSvc.PodSandboxStatusVerbose(pod.Id)
			require.NoError(t, err)
			assert.Equal(t, createdAt[pod.Id], pod.CreatedAt)
			assert.Equal(t, pod.CreatedAt, resp.Status.CreatedAt)
			assert.Equal(t, pod.State, resp.Status.State)
			switch pod.Id {
			case firstPodCtx.id:
				assert.Equal(t, criruntime.PodSandboxState_SANDBOX_READY, pod.State)

				var info podsandboxtypes.SandboxInfo
				require.NoError(t, json.Unmarshal([]byte(resp.Info["info"]), &info))
				assert.Equal(t, resources.CpuShares, info.Resources.GetLinux().GetCpuShares())

				cntrs, err := rSvc.ListContainers(&criruntime.ContainerFilter{
					PodSandboxId: pod.Id,
				})
				require.NoError(t, err)
				require.Equal(t, 3, len(cntrs))

				for _, cntr := range cntrs {
					switch cntr.Id {
					case cn1InFirstPod:
						assert.Equal(t, criruntime.ContainerState_CONTAINER_RUNNING, cntr.State)
					case cn2InFirstPod:
						assert.Equal(t, criruntime.ContainerState_CONTAINER_CREATED, cntr.State)
					case cn3InFirstPod:
						assert.Equal(t, criruntime.ContainerState_CONTAINER_EXITED, cntr.State)
					default:
						t.Errorf("unexpected container %s in %s", cntr.Id, pod.Id)
					}
				}

			case secondPodCtx.id:
				assert.Equal(t, criruntime.PodSandboxState_SANDBOX_NOTREADY, pod.State)

			case thirdPodCtx.id:
				assert.Equal(t, criruntime.PodSandboxState_SANDBOX_NOTREADY, pod.State)

				cntrs, err := rSvc.ListContainers(&criruntime.ContainerFilter{
					PodSandboxId: pod.Id,
				})
				require.NoError(t, err)
				require.Equal(t, 1, len(cntrs))
				assert.Equal(t, criruntime.ContainerState_CONTAINER_EXITED, cntrs[0].State)

			default:
				t.Errorf("unexpected pod %s", pod.Id)
			}
		}
	}
	return []upgradeVerifyCaseFunc{verifyFunc}, hookFunc
}

func execToExistingContainer(t *testing.T, _ int,
	rSvc *remote.RuntimeService, iSvc *remote.ImageService) ([]upgradeVerifyCaseFunc, beforeUpgradeHookFunc) {

	var busyboxImage = images.Get(images.BusyBox)

	pullImagesByCRI(t, iSvc, busyboxImage)

	podLogDir := t.TempDir()
	podCtx := newPodTCtx(t, rSvc, "running", "sandbox", WithPodLogDirectory(podLogDir))

	cntrLogName := "running#0.log"
	cnID := podCtx.createContainer("running", busyboxImage,
		criruntime.ContainerState_CONTAINER_RUNNING,
		WithCommand("sh", "-c", "while true; do date; sleep 1; done"),
		WithLogPath(cntrLogName),
	)

	// NOTE: Wait for containerd to flush data into log
	time.Sleep(2 * time.Second)

	verifyFunc := func(t *testing.T, rSvc *remote.RuntimeService, _ *remote.ImageService) {
		pods, err := rSvc.ListPodSandbox(nil)
		require.NoError(t, err)
		require.Len(t, pods, 1)

		cntrs, err := rSvc.ListContainers(&criruntime.ContainerFilter{
			PodSandboxId: pods[0].Id,
		})
		require.NoError(t, err)
		require.Equal(t, 1, len(cntrs))
		assert.Equal(t, criruntime.ContainerState_CONTAINER_RUNNING, cntrs[0].State)
		assert.Equal(t, cnID, cntrs[0].Id)

		logPath := filepath.Join(podLogDir, cntrLogName)

		// NOTE: containerd should recover container's IO as well
		t.Logf("Check container's log %s", logPath)

		logSizeChange := false
		curSize := getFileSize(t, logPath)
		for range 30 {
			time.Sleep(1 * time.Second)

			if curSize < getFileSize(t, logPath) {
				logSizeChange = true
				break
			}
		}
		require.True(t, logSizeChange)

		t.Log("Run ExecSync")
		stdout, stderr, err := rSvc.ExecSync(cntrs[0].Id, []string{"echo", "-n", "true"}, 0)
		require.NoError(t, err)
		require.Len(t, stderr, 0)
		require.Equal(t, "true", string(stdout))
	}
	return []upgradeVerifyCaseFunc{verifyFunc}, nil
}

// getFileSize returns file's size.
func getFileSize(t *testing.T, filePath string) int64 {
	st, err := os.Stat(filePath)
	require.NoError(t, err)
	return st.Size()
}

func shouldManipulateContainersInPodAfterUpgrade(t *testing.T, _ int,
	rSvc *remote.RuntimeService, iSvc *remote.ImageService) ([]upgradeVerifyCaseFunc, beforeUpgradeHookFunc) {
	shimConns := []shimConn{}

	var busyboxImage = images.Get(images.BusyBox)

	pullImagesByCRI(t, iSvc, busyboxImage)

	podCtx := newPodTCtx(t, rSvc, "running-pod", "sandbox")

	cntr1 := podCtx.createContainer("running", busyboxImage,
		criruntime.ContainerState_CONTAINER_RUNNING,
		WithCommand("sleep", "1d"))

	t.Logf("Building shim connect for container %s", cntr1)
	shimConns = append(shimConns, buildShimClientFromBundle(t, rSvc, cntr1))

	cntr2 := podCtx.createContainer("created", busyboxImage,
		criruntime.ContainerState_CONTAINER_CREATED,
		WithCommand("sleep", "1d"))

	cntr3 := podCtx.createContainer("stopped", busyboxImage,
		criruntime.ContainerState_CONTAINER_EXITED,
		WithCommand("sleep", "1d"))

	verifyFunc := func(t *testing.T, rSvc *remote.RuntimeService, _ *remote.ImageService) {
		// TODO(fuweid): make svc re-connect to new socket
		podCtx.rSvc = rSvc

		t.Log("Manipulating containers in the previous pod")

		// For the running container, we get status and stats of it,
		// exec and execsync in it, stop and remove it
		checkContainerState(t, rSvc, cntr1, criruntime.ContainerState_CONTAINER_RUNNING)

		t.Logf("Preparing attachable exec for container %s", cntr1)
		_, err := rSvc.Exec(&criruntime.ExecRequest{
			ContainerId: cntr1,
			Cmd:         []string{"/bin/sh"},
			Stderr:      false,
			Stdout:      true,
			Stdin:       true,
			Tty:         true,
		})
		require.NoError(t, err)

		t.Logf("Stopping container %s", cntr1)
		require.NoError(t, rSvc.StopContainer(cntr1, 0))
		checkContainerState(t, rSvc, cntr1, criruntime.ContainerState_CONTAINER_EXITED)

		cntr1DataDir := podCtx.containerDataDir(cntr1)
		t.Logf("Container %s's data dir %s should be remained until RemoveContainer", cntr1, cntr1DataDir)
		_, err = os.Stat(cntr1DataDir)
		require.NoError(t, err)

		t.Logf("Starting created container %s", cntr2)
		checkContainerState(t, rSvc, cntr2, criruntime.ContainerState_CONTAINER_CREATED)

		require.NoError(t, rSvc.StartContainer(cntr2))
		checkContainerState(t, rSvc, cntr2, criruntime.ContainerState_CONTAINER_RUNNING)

		t.Logf("Building shim connect for container %s", cntr2)
		shimConns = append(shimConns, buildShimClientFromBundle(t, rSvc, cntr2))

		t.Logf("Stopping running container %s", cntr2)
		require.NoError(t, rSvc.StopContainer(cntr2, 0))
		checkContainerState(t, rSvc, cntr2, criruntime.ContainerState_CONTAINER_EXITED)

		t.Logf("Removing exited container %s", cntr3)
		checkContainerState(t, rSvc, cntr3, criruntime.ContainerState_CONTAINER_EXITED)

		cntr3DataDir := podCtx.containerDataDir(cntr3)
		_, err = os.Stat(cntr3DataDir)
		require.NoError(t, err)

		require.NoError(t, rSvc.RemoveContainer(cntr3))

		t.Logf("Container %s's data dir %s should be deleted after RemoveContainer", cntr3, cntr3DataDir)
		_, err = os.Stat(cntr3DataDir)
		require.True(t, os.IsNotExist(err))

		// Create a new container in the previous pod, start, stop, and remove it
		cntr4 := podCtx.createContainer("runinpreviouspod", busyboxImage,
			criruntime.ContainerState_CONTAINER_RUNNING,
			WithCommand("sleep", "1d"))

		t.Logf("Building shim connect for container %s", cntr4)
		shimConns = append(shimConns, buildShimClientFromBundle(t, rSvc, cntr4))

		podCtx.stop(true)
		podDataDir := podCtx.dataDir()

		t.Logf("Pod %s's data dir %s should be deleted", podCtx.id, podDataDir)
		_, err = os.Stat(podDataDir)
		require.True(t, os.IsNotExist(err))

		cntrDataDir := filepath.Dir(cntr3DataDir)
		t.Logf("Containers data dir %s should be empty", cntrDataDir)
		ents, err := os.ReadDir(cntrDataDir)
		require.NoError(t, err)
		require.Len(t, ents, 0, cntrDataDir)

		t.Log("Creating new running container in new pod")
		pod2Ctx := newPodTCtx(t, rSvc, "running-pod-2", "sandbox")
		pod2Cntr := pod2Ctx.createContainer("running", busyboxImage,
			criruntime.ContainerState_CONTAINER_RUNNING,
			WithCommand("sleep", "1d"))

		t.Logf("Building shim connect for container %s", pod2Cntr)
		shimConns = append(shimConns, buildShimClientFromBundle(t, rSvc, pod2Cntr))

		pod2Ctx.stop(true)

		// If connection is closed, it means the shim process exits.
		for _, shimCli := range shimConns {
			t.Logf("Checking container %s's shim client", shimCli.cntrID)
			_, err = shimCli.cli.Connect(context.Background(), &apitask.ConnectRequest{})
			assert.ErrorContains(t, err, "ttrpc: closed", "should be closed after deleting pod")
		}
	}
	return []upgradeVerifyCaseFunc{verifyFunc}, nil
}

func shouldRecoverExistingImages(t *testing.T, _ int,
	_ *remote.RuntimeService, iSvc *remote.ImageService) ([]upgradeVerifyCaseFunc, beforeUpgradeHookFunc) {

	images := []string{images.Get(images.BusyBox), images.Get(images.Alpine)}
	expectedRefs := pullImagesByCRI(t, iSvc, images...)

	verifyFunc := func(t *testing.T, _ *remote.RuntimeService, iSvc *remote.ImageService) {
		t.Log("List all images")
		res, err := iSvc.ListImages(nil)
		require.NoError(t, err)
		require.Len(t, res, 2)

		for idx, img := range images {
			t.Logf("Check image %s status", img)
			gotImg, err := iSvc.ImageStatus(&criruntime.ImageSpec{Image: img})
			require.NoError(t, err)
			require.Equal(t, expectedRefs[idx], gotImg.Id)
		}
	}
	return []upgradeVerifyCaseFunc{verifyFunc}, nil
}

// shouldParseMetricDataCorrectly is to check new release containerd can parse
// metric data from existing shim created by previous release.
func shouldParseMetricDataCorrectly(t *testing.T, _ int,
	rSvc *remote.RuntimeService, iSvc *remote.ImageService) ([]upgradeVerifyCaseFunc, beforeUpgradeHookFunc) {

	imageName := images.Get(images.BusyBox)
	pullImagesByCRI(t, iSvc, imageName)

	scriptVolume := t.TempDir()
	scriptInHost := filepath.Join(scriptVolume, "run.sh")

	fileSize := 1024 * 1024 * 96 // 96 MiB
	require.NoError(t, os.WriteFile(scriptInHost, fmt.Appendf(nil, `#!/bin/sh
set -euo pipefail

head -c %d </dev/urandom >/tmp/log

# increase page cache usage
for i in {1..10}; do
  cat /tmp/log > /dev/null
done

echo "ready"

while true; do
  cat /tmp/log > /dev/null
  sleep 1
done
`, fileSize,
	), 0600))

	podLogDir := t.TempDir()
	podCtx := newPodTCtx(t, rSvc, "running", "sandbox", WithPodLogDirectory(podLogDir))

	scriptInContainer := "/run.sh"
	cntrLogName := "running#0.log"

	cntr := podCtx.createContainer("app", imageName,
		criruntime.ContainerState_CONTAINER_RUNNING,
		WithCommand("sh", scriptInContainer),
		WithVolumeMount(scriptInHost, scriptInContainer),
		WithLogPath(cntrLogName),
	)

	verifyFunc := func(t *testing.T, rSvc *remote.RuntimeService, _ *remote.ImageService) {
		checkContainerState(t, rSvc, cntr, criruntime.ContainerState_CONTAINER_RUNNING)

		logPath := filepath.Join(podLogDir, cntrLogName)

		t.Log("Warm-up page cache")
		isReady := false
		for i := 0; i < 30 && !isReady; i++ {
			data, err := os.ReadFile(logPath)
			require.NoError(t, err)

			isReady = strings.Contains(string(data), "ready")

			time.Sleep(1 * time.Second)
		}
		require.True(t, isReady, "warm-up page cache")

		stats, err := rSvc.ContainerStats(cntr)
		require.NoError(t, err)

		data, err := json.MarshalIndent(stats, "", "  ")
		require.NoError(t, err)
		t.Logf("Dump container %s's metric: \n%s", cntr, string(data))

		// NOTE: Just in case that part of inactive cache has been reclaimed.
		expectedBytes := uint64(fileSize * 2 / 3)
		require.True(t, stats.GetMemory().GetUsageBytes().GetValue() > expectedBytes)
	}
	return []upgradeVerifyCaseFunc{verifyFunc}, nil
}

func newPodTCtx(t *testing.T, rSvc *remote.RuntimeService,
	name, ns string, opts ...PodSandboxOpts) *podTCtx {

	sbConfig := PodSandboxConfig(name, ns, opts...)
	sbID, err := rSvc.RunPodSandbox(sbConfig, "" /* default runtime */)
	require.NoError(t, err)

	return &podTCtx{
		t:    t,
		id:   sbID,
		name: name,
		ns:   ns,
		cfg:  sbConfig,
		rSvc: rSvc,
	}
}

// podTCtx is used to construct pod.
type podTCtx struct {
	t    *testing.T
	id   string
	name string
	ns   string
	cfg  *criruntime.PodSandboxConfig
	rSvc *remote.RuntimeService
}

// createContainer creates a container in that pod.
func (pCtx *podTCtx) createContainer(name, imageRef string, wantedState criruntime.ContainerState, opts ...ContainerOpts) string {
	t := pCtx.t

	cfg := ContainerConfig(name, imageRef, opts...)
	cnID, err := pCtx.rSvc.CreateContainer(pCtx.id, cfg, pCtx.cfg)
	require.NoError(t, err)

	switch wantedState {
	case criruntime.ContainerState_CONTAINER_CREATED:
		// no-op
	case criruntime.ContainerState_CONTAINER_RUNNING:
		require.NoError(t, pCtx.rSvc.StartContainer(cnID))
	case criruntime.ContainerState_CONTAINER_EXITED:
		require.NoError(t, pCtx.rSvc.StartContainer(cnID))
		require.NoError(t, pCtx.rSvc.StopContainer(cnID, 0))
	default:
		t.Fatalf("unsupport state %s", wantedState)
	}
	return cnID
}

// containerDataDir returns container metadata dir maintained by CRI plugin.
func (pCtx *podTCtx) containerDataDir(cntrID string) string {
	t := pCtx.t

	// check if container exists
	status, err := pCtx.rSvc.ContainerStatus(cntrID)
	require.NoError(t, err)

	cfg := criRuntimeInfo(t, pCtx.rSvc)

	rootDir := cfg["rootDir"].(string)
	return filepath.Join(rootDir, "containers", status.Id)
}

// shimPid returns shim's pid.
func (pCtx *podTCtx) shimPid(version int) uint32 {
	t := pCtx.t
	cfg := criRuntimeInfo(t, pCtx.rSvc)

	ctx := namespaces.WithNamespace(context.Background(), "k8s.io")

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	shimCli := connectToShim(ctx, t, cfg["containerdEndpoint"].(string), version, pCtx.id)
	return shimPid(ctx, t, shimCli)
}

// shimConn is a wrapper for shim client with container ID.
type shimConn struct {
	cntrID string
	cli    shimcore.TaskServiceClient
}

// buildShimClientFromBundle builds a shim client from the bundle directory of the container.
func buildShimClientFromBundle(t *testing.T, rSvc *remote.RuntimeService, cid string) shimConn {
	return buildShimClientFromNamespacedBundle(t, rSvc, "k8s.io", cid)
}

func buildShimClientFromNamespacedBundle(t *testing.T, rSvc *remote.RuntimeService, namespace, cid string) shimConn {
	cfg := criRuntimeInfo(t, rSvc)

	bundleDir := filepath.Join(
		filepath.Dir(cfg["stateDir"].(string)),
		"io.containerd.runtime.v2.task",
		namespace,
		cid,
	)

	t.Logf("Building shim client from bundle %s for container %s", bundleDir, cid)

	version := 2
	addr := ""

	bootstrapJSON := filepath.Join(bundleDir, "bootstrap.json")
	addressPath := filepath.Join(bundleDir, "address")

	_, err := os.Stat(bootstrapJSON)
	switch {
	case err == nil:
		rawJSON, err := os.ReadFile(bootstrapJSON)
		require.NoError(t, err, "failed to read bootstrap.json for container %s", cid)
		var bootstrapData map[string]any
		err = json.Unmarshal(rawJSON, &bootstrapData)
		require.NoError(t, err, "failed to unmarshal bootstrap.json for container %s", cid)

		version = int(bootstrapData["version"].(float64))
		addr = strings.TrimPrefix(bootstrapData["address"].(string), "unix://")

	case os.IsNotExist(err):
		address, err := shimbinary.ReadAddress(addressPath)
		require.NoError(t, err, "failed to read address for container %s", cid)
		addr = strings.TrimPrefix(address, "unix://")
	default:
		require.NoError(t, err, "failed to stat bootstrap.json for container %s", cid)
	}

	conn, err := net.Dial("unix", addr)
	require.NoError(t, err)

	client := ttrpc.NewClient(conn)
	cli, err := shimcore.NewTaskClient(client, version)
	require.NoError(t, err)
	return shimConn{
		cntrID: cid,
		cli:    cli,
	}
}

// dataDir returns pod metadata dir maintained by CRI plugin.
func (pCtx *podTCtx) dataDir() string {
	t := pCtx.t

	cfg := criRuntimeInfo(t, pCtx.rSvc)
	rootDir := cfg["rootDir"].(string)
	return filepath.Join(rootDir, "sandboxes", pCtx.id)
}

// imageVolumeDir returns the image volume directory for this pod.
func (pCtx *podTCtx) imageVolumeDir() string {
	t := pCtx.t

	cfg := criRuntimeInfo(t, pCtx.rSvc)
	stateDir := cfg["stateDir"].(string)
	return filepath.Join(stateDir, "image-volumes", pCtx.id)
}

// stop stops that pod.
func (pCtx *podTCtx) stop(remove bool) {
	t := pCtx.t

	t.Logf("Stopping pod %s", pCtx.id)
	require.NoError(t, pCtx.rSvc.StopPodSandbox(pCtx.id))
	if remove {
		t.Logf("Removing pod %s", pCtx.id)
		require.NoError(t, pCtx.rSvc.RemovePodSandbox(pCtx.id))
	}
}

// criRuntimeInfo dumps CRI config.
func criRuntimeInfo(t *testing.T, svc *remote.RuntimeService) map[string]any {
	resp, err := svc.Status()
	require.NoError(t, err)

	cfg := map[string]any{}
	err = json.Unmarshal([]byte(resp.GetInfo()["config"]), &cfg)
	require.NoError(t, err)

	return cfg
}

// checkContainerState checks container's state.
func checkContainerState(t *testing.T, svc *remote.RuntimeService, name string, expected criruntime.ContainerState) {
	t.Logf("Checking container %s state", name)
	status, err := svc.ContainerStatus(name)
	require.NoError(t, err)
	assert.Equal(t, expected, status.State)
}

// pullImagesByCRI pulls images by CRI.
func pullImagesByCRI(t *testing.T, svc *remote.ImageService, images ...string) []string {
	expectedRefs := make([]string, 0, len(images))

	for _, image := range images {
		t.Logf("Pulling image %q", image)
		imgRef, err := svc.PullImage(&criruntime.ImageSpec{Image: image}, nil, nil, "")
		require.NoError(t, err)
		expectedRefs = append(expectedRefs, imgRef)
	}
	return expectedRefs
}

// cleanupPods deletes all the pods based on the CRI runtime connection.
func cleanupPods(t *testing.T, criRuntimeService *remote.RuntimeService) {
	pods, err := criRuntimeService.ListPodSandbox(nil)
	require.NoError(t, err)

	for _, pod := range pods {
		assert.NoError(t, criRuntimeService.StopPodSandbox(pod.Id))
		assert.NoError(t, criRuntimeService.RemovePodSandbox(pod.Id))
	}
}

// previousReleaseCtrdConfig returns containerd config with previous release
// shim binary.
func previousReleaseCtrdConfig(previousReleaseBinDir string) []byte {
	// NOTE: Config version 3 is the oldest version understood by every
	// release in the test matrix (see the configuration version table in
	// RELEASES.md). Bump it once the matrix no longer includes a release
	// predating the next version.
	return fmt.Appendf(nil, `
version = 3

[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc]
  runtime_type = "io.containerd.runc.v2"
  runtime_path = "%s/bin/containerd-shim-runc-v2"
`,
		previousReleaseBinDir)
}

// newCRIRuntimeService returns a CRI runtime client based on the grpc address.
func newCRIRuntimeService(t *testing.T, address string) *remote.RuntimeService {
	service, err := remote.NewRuntimeService(address, 1*time.Minute)
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, service.Close(context.Background()))
	})
	return service
}

// newCRIImageService returns a CRI image client based on the grpc address.
func newCRIImageService(t *testing.T, address string) *remote.ImageService {
	service, err := remote.NewImageService(address, 1*time.Minute)
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, service.Close(context.Background()))
	})
	return service
}

func startCtrd(d *daemon.Daemon) error {
	if err := d.Start(); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return d.WaitReady(ctx, daemon.CRIReady)
}

func stopCtrd(d *daemon.Daemon) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	return d.Stop(ctx)
}

// dumpFileContent dumps file content into t.Log.
func dumpFileContent(t *testing.T, filePath string) {
	f, err := os.Open(filePath)
	require.NoError(t, err)
	defer f.Close()

	r := bufio.NewReader(f)
	for {
		line, err := r.ReadString('\n')
		switch err {
		case nil:
			t.Log(strings.TrimSuffix(line, "\n"))
		case io.EOF:
			return
		default:
			require.NoError(t, err)
		}
	}
}
