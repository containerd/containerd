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

package fault

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/containerd/containerd/v2/integration/chaos/utils"
)

const (
	ShimBinary            = "containerd-shim-runc-fp-v1"
	CNIPlugin             = "cni-bridge-fp"
	shimPrefix            = "io.containerd.runtime.v2.shim.failpoint."
	ShimAnnotationPattern = shimPrefix + "*"
	cniConfPath           = "failpoint.cni.containerd.io/confpath"
)

type sandboxRule interface {
	match(*runtimeapi.PodSandboxConfig) bool
	annotate(*runtimeapi.PodSandboxConfig) error
}

type Sandbox struct {
	rules   []sandboxRule
	enabled atomic.Bool
}

func NewSandbox(cniConfDir string) *Sandbox {
	return &Sandbox{
		rules: []sandboxRule{
			cniRule{cniConfDir: cniConfDir, terms: map[string]string{"cmdAdd": "1*error(cni-add-error)"}},
			cniRule{cniConfDir: cniConfDir, terms: map[string]string{"cmdAdd": "1*delay(3000)"}},
			cniRule{cniConfDir: cniConfDir, terms: map[string]string{"cmdDel": "1*error(cni-del-error)"}},
			shimRule{"Create": "1*off->1*error(shim-create-error)"},
			shimRule{"Start": "1*off->1*error(shim-start-error)"},
			shimRule{"Start": "1*off->1*delay(3000)"},
			shimRule{"Exec": "1*error(shim-exec-error)"},
		},
	}
}

func (s *Sandbox) Name() string {
	return "sandbox-failpoints"
}

func (s *Sandbox) Inject(context.Context) (Restorer, error) {
	s.enabled.Store(true)
	return restoreFunc(func(context.Context) error {
		s.enabled.Store(false)
		return nil
	}), nil
}

func (s *Sandbox) UnaryClientInterceptor() grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if r, ok := req.(*runtimeapi.RunPodSandboxRequest); ok && s.enabled.Load() && r.GetConfig() != nil {
			cloned := proto.CloneOf(r)
			if err := s.pickRule(cloned.Config).annotate(cloned.Config); err != nil {
				return err
			}
			req = cloned
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

func (s *Sandbox) pickRule(cfg *runtimeapi.PodSandboxConfig) sandboxRule {
	matched := make([]sandboxRule, 0, len(s.rules))
	for _, r := range s.rules {
		if r.match(cfg) {
			matched = append(matched, r)
		}
	}
	return utils.RandomPick(matched)
}

type shimRule map[string]string

func (shimRule) match(*runtimeapi.PodSandboxConfig) bool {
	return true
}

func (r shimRule) annotate(cfg *runtimeapi.PodSandboxConfig) error {
	for method, expr := range r {
		setAnnotation(cfg, shimPrefix+method, expr)
	}
	return nil
}

type cniRule struct {
	cniConfDir string
	terms      map[string]string
}

func (cniRule) match(cfg *runtimeapi.PodSandboxConfig) bool {
	return cfg.GetLinux().GetSecurityContext().GetNamespaceOptions().GetNetwork() != runtimeapi.NamespaceMode_NODE
}

func (r cniRule) annotate(cfg *runtimeapi.PodSandboxConfig) error {
	conf, err := writeCNIConf(r.cniConfDir, r.terms)
	if err != nil {
		return err
	}
	setAnnotation(cfg, cniConfPath, conf)
	return nil
}

func setAnnotation(cfg *runtimeapi.PodSandboxConfig, key, val string) {
	if cfg.Annotations == nil {
		cfg.Annotations = map[string]string{}
	}
	cfg.Annotations[key] = val
}

func writeCNIConf(dir string, terms map[string]string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	data, err := json.Marshal(terms)
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "cni-failpoint-*.json")
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	return f.Name(), errors.Join(err, f.Close())
}
