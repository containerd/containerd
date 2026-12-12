//go:build linux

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

package node

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"text/template"

	"github.com/containerd/containerd/v2/integration/images"
	"github.com/containerd/containerd/v2/integration/internal/daemon"
)

const (
	cniBinDir        = "/opt/cni/bin"
	defaultCNIPlugin = "bridge"
	cniNetwork       = "chaos"
)

var containerdTOML = template.Must(template.New("containerd").Option("missingkey=error").Parse(`version = 4
[cgroup]
  path = "{{.DaemonCgroup}}"
[plugins.'io.containerd.nri.v1.nri']
  disable = true
[plugins.'io.containerd.shim.v1.manager']
  socket_dir = "{{.ShimSockets}}"
[plugins.'io.containerd.cri.v1.images'.pinned_images]
  sandbox = "{{.PauseImage}}"
[plugins.'io.containerd.cri.v1.runtime']
  netns_mounts_under_state_dir = true
[plugins.'io.containerd.cri.v1.runtime'.cni]
  conf_dir = "{{.CNIConfDir}}"
  use_internal_loopback = true
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc]
  runtime_type = "io.containerd.runc.v2"
{{- if .Shim}}
  runtime_path = "{{.Shim}}"
{{- end}}
{{- if .PodAnnotations}}
  pod_annotations = [{{range $i, $a := .PodAnnotations}}{{if $i}}, {{end}}"{{$a}}"{{end}}]
{{- end}}
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc.options]
  ShimCgroup = "{{.ShimCgroup}}"
  Root = "{{.RuncRoot}}"
`))

var cniConflist = template.Must(template.New("cni").Option("missingkey=error").Parse(`{
  "cniVersion": "1.0.0",
  "name": "{{.Network}}",
  "plugins": [{
    "type": "{{.Plugin}}",
    "bridge": "cni-chaos",
    "capabilities": {"io.kubernetes.cri.pod-annotations": true},
    "ipam": {"type": "host-local", "subnet": "192.0.2.0/24", "dataDir": "{{.IPAMDir}}"}
  }]
}
`))

func (n *Node) prepareConfigs() error {
	values, err := n.configValues()
	if err != nil {
		return err
	}
	toml, err := render(containerdTOML, values)
	if err != nil {
		return err
	}
	n.daemon.Update(func(c *daemon.Config) { c.ConfigTOML = toml })

	return n.writeCNITemplate(values)
}

func (n *Node) configValues() (map[string]any, error) {
	var shim string
	if n.cfg.ShimBinary != "" {
		var err error
		if shim, err = exec.LookPath(n.cfg.ShimBinary); err != nil {
			return nil, err
		}
	}
	plugin := cmp.Or(n.cfg.CNIPlugin, defaultCNIPlugin)
	pluginPath := filepath.Join(cniBinDir, plugin)
	if _, err := os.Stat(pluginPath); err != nil {
		return nil, fmt.Errorf("CNI plugin %q: %w", pluginPath, err)
	}
	return map[string]any{
		"DaemonCgroup":   n.Cgroups.Daemon,
		"ShimSockets":    n.shimSockets(),
		"PauseImage":     images.Get(images.Pause),
		"CNIConfDir":     n.cniConfDir(),
		"Shim":           shim,
		"PodAnnotations": n.cfg.PodAnnotations,
		"ShimCgroup":     n.Cgroups.Shims,
		"RuncRoot":       filepath.Join(n.cfg.Dir, "runc"),
		"Network":        cniNetwork,
		"Plugin":         plugin,
		"IPAMDir":        n.ipamDir(),
	}, nil
}

func (n *Node) cniConfDir() string {
	return filepath.Join(n.cfg.Dir, "cni")
}

func (n *Node) ipamDir() string {
	return filepath.Join(n.cfg.Dir, "ipam")
}

func (n *Node) writeCNITemplate(values any) error {
	data, err := render(cniConflist, values)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(n.cniConfDir(), 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(n.cniConfDir(), "chaos.conflist"), data, 0o600)
}

func render(tmpl *template.Template, values any) ([]byte, error) {
	var out bytes.Buffer
	err := tmpl.Execute(&out, values)
	return out.Bytes(), err
}
