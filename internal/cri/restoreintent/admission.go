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

package restoreintent

import (
	"fmt"
	"runtime"
	"strings"
	"sync"

	"github.com/containerd/errdefs"
)

const (
	LogicalX86Template   = "firecracker-x86-v1"
	LogicalARM64Template = "firecracker-arm64-v1"
	ProfileIntelT2       = "intel-t2-v1"
	ProfileARM64Baseline = "arm64-baseline-v1"
)

// DefaultCPUProfile is the CPU-template value compared against a restore
// manifest when the target node has not been told otherwise. It keeps the
// historical T2 value so nodes that admit T2-sourced checkpoints behave
// exactly as before.
const DefaultCPUProfile = "T2"

// targetCPUProfile is the configured CPU-template identity of this node. It is
// process-wide and set once at CRI startup from configuration rather than
// threaded through every Resolve call.
var (
	targetCPUProfileMu sync.RWMutex
	targetCPUProfile   = DefaultCPUProfile
)

// SetTargetCPUProfile records the CPU-template identity this node reports for
// restore admission. An empty value restores the historical T2 default.
func SetTargetCPUProfile(profile string) {
	targetCPUProfileMu.Lock()
	defer targetCPUProfileMu.Unlock()
	if strings.TrimSpace(profile) == "" {
		targetCPUProfile = DefaultCPUProfile
		return
	}
	targetCPUProfile = strings.TrimSpace(profile)
}

// TargetCPUProfile returns the CPU-template identity used for restore
// admission.
func TargetCPUProfile() string {
	targetCPUProfileMu.RLock()
	defer targetCPUProfileMu.RUnlock()
	return targetCPUProfile
}

type ProfileAdmission struct {
	LogicalTemplate string `json:"logical_template"`
	ProfileID       string `json:"profile_id"`
	Architecture    string `json:"architecture"`
	CPUTemplate     string `json:"cpu_template"`
	Firecracker     string `json:"firecracker"`
	Jailer          string `json:"jailer"`
	Kernel          string `json:"kernel"`
	Rootfs          string `json:"rootfs"`
	Shim            string `json:"shim"`
	Agent           string `json:"agent"`
	Status          string `json:"status"`
	Evidence        string `json:"evidence"`
}

type TargetProfile struct {
	Architecture string
	CPUTemplate  string
	Firecracker  string
	Jailer       string
	Kernel       string
	Rootfs       string
	Shim         string
	Agent        string
}

func (p ProfileAdmission) bom() []string {
	return []string{p.Firecracker, p.Jailer, p.Kernel, p.Rootfs, p.Shim, p.Agent}
}

func (target TargetProfile) bom() []string {
	return []string{target.Firecracker, target.Jailer, target.Kernel, target.Rootfs, target.Shim, target.Agent}
}

func (p ProfileAdmission) Validate(target TargetProfile) error {
	return ValidateProfileAdmission(p, target)
}

func ValidateProfileAdmission(p ProfileAdmission, target TargetProfile) error {
	if p.LogicalTemplate == "" || p.ProfileID == "" || p.Architecture == "" || p.Status == "" {
		return fmt.Errorf("incomplete profile admission: %w", errdefs.ErrInvalidArgument)
	}
	if p.Status != "verified" || p.Evidence == "" {
		return fmt.Errorf("profile %q is not evidence-verified: %w", p.ProfileID, errdefs.ErrFailedPrecondition)
	}
	if target.Architecture == "" {
		target.Architecture = runtime.GOARCH
	}
	normalize := func(arch string) string {
		arch = strings.ToLower(strings.TrimSpace(arch))
		switch arch {
		case "x86_64":
			return "amd64"
		case "aarch64":
			return "arm64"
		default:
			return arch
		}
	}
	if normalize(p.Architecture) != normalize(target.Architecture) {
		return fmt.Errorf("profile architecture %q does not match target %q: %w", p.Architecture, target.Architecture, errdefs.ErrInvalidArgument)
	}
	if p.CPUTemplate != "" && target.CPUTemplate != "" && p.CPUTemplate != target.CPUTemplate {
		return fmt.Errorf("profile CPU template %q does not match target %q: %w", p.CPUTemplate, target.CPUTemplate, errdefs.ErrInvalidArgument)
	}
	for i, declared := range p.bom() {
		if declared != "" && target.bom()[i] != "" && declared != target.bom()[i] {
			return fmt.Errorf("profile BOM component %d does not match target: %w", i, errdefs.ErrInvalidArgument)
		}
	}
	return nil
}
