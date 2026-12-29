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

package client

import (
	"context"
	"testing"

	"github.com/containerd/errdefs"
)

func TestWithRestoreFromPath(t *testing.T) {
	info := &TaskInfo{}
	if err := WithRestoreFromPath("/trusted/manifest")(context.Background(), nil, info); err != nil {
		t.Fatal(err)
	}
	if info.Checkpoint == nil || info.Checkpoint.Annotations["RestoreFromPath"] != "/trusted/manifest" {
		t.Fatalf("restore checkpoint option not set: %#v", info.Checkpoint)
	}
}

func TestWithTrustedVMRestore(t *testing.T) {
	info := &TaskInfo{}
	if err := WithTrustedVMRestore("/trusted/manifest", RestorePhaseSandbox, true)(context.Background(), nil, info); err != nil {
		t.Fatal(err)
	}
	annotations := info.Checkpoint.Annotations
	if annotations[RestorePhaseAnnotation] != "sandbox" || annotations[RestoreDeferStartAnnotation] != "true" {
		t.Fatalf("unexpected annotations: %#v", annotations)
	}
}

func TestRestoreTaskInfoPreservesTrustedVMDescriptor(t *testing.T) {
	info, err := restoreTaskInfo(context.Background(), nil, "/criu/import", WithTrustedVMRestore("/trusted/artifact", RestorePhaseWorkload, true))
	if err != nil {
		t.Fatal(err)
	}
	annotations := info.Checkpoint.Annotations
	if annotations["RestoreFromPath"] != "/trusted/artifact" || annotations[RestorePhaseAnnotation] != "workload" {
		t.Fatalf("trusted restore descriptor overwritten: %#v", annotations)
	}
}

func TestRestoreTaskInfoDefaultsToCRIUPath(t *testing.T) {
	info, err := restoreTaskInfo(context.Background(), nil, "/criu/import")
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Checkpoint.Annotations["RestoreFromPath"]; got != "/criu/import" {
		t.Fatalf("restore path = %q, want CRIU import path", got)
	}
}

func TestWithTrustedVMRestoreRejectsPhase(t *testing.T) {
	if err := WithTrustedVMRestore("/trusted/manifest", RestorePhase("invalid"), true)(context.Background(), nil, &TaskInfo{}); !errdefs.IsInvalidArgument(err) {
		t.Fatalf("invalid phase error = %v, want invalid argument", err)
	}
}

func TestWithRestoreFromPathRejectsEmpty(t *testing.T) {
	if err := WithRestoreFromPath("")(context.Background(), nil, &TaskInfo{}); !errdefs.IsInvalidArgument(err) {
		t.Fatalf("empty restore path error = %v, want invalid argument", err)
	}
}
