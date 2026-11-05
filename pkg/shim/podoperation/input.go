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

package podoperation

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
)

const checkpointInputOwnerFile = ".containerd-pod-restore"

type checkpointInputOwner struct {
	Operation
	Namespace   string `json:"namespace"`
	ContainerID string `json:"containerID"`
}

func checkpointInputDirectory(runtimeRoot, namespace string, operation Operation) (string, error) {
	if !filepath.IsAbs(runtimeRoot) {
		return "", fmt.Errorf("restore input ownership requires an absolute runtime root: %w", errdefs.ErrFailedPrecondition)
	}
	if err := operation.Validate(); err != nil {
		return "", err
	}
	if operation.Kind != Restore || namespace == "" {
		return "", errdefs.ErrInvalidArgument
	}
	return filepath.Join(runtimeRoot, "pod-restore-inputs", fmt.Sprintf("%x", sha256.Sum256([]byte(namespace))), fmt.Sprintf("%x", sha256.Sum256([]byte(operation.ID)))), nil
}

// CreateCheckpointInput records ownership before a deferred restore can read
// input. The directory survives transport loss and belongs to this daemon only.
func CreateCheckpointInput(ctx context.Context, runtimeRoot, target string) (path string, retErr error) {
	runtimeRoot = filepath.Clean(runtimeRoot)
	operation, owned, err := FromContext(ctx)
	if err != nil {
		return "", err
	}
	if !owned || operation.Kind != Restore || target == "" {
		return "", errdefs.ErrInvalidArgument
	}
	namespace, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return "", err
	}
	directory, err := checkpointInputDirectory(runtimeRoot, namespace, operation)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		return "", err
	}
	path, err = os.MkdirTemp(directory, "input-")
	if err != nil {
		return "", err
	}
	defer func() {
		if retErr != nil {
			_ = os.RemoveAll(path)
		}
	}()
	if err := MarkCheckpointInput(ctx, path, target); err != nil {
		return path, err
	}
	// Persist each newly created ancestor, including the operation directory.
	for current := path; ; current = filepath.Dir(current) {
		dir, err := os.Open(current)
		if err != nil {
			return path, err
		}
		err = errors.Join(dir.Sync(), dir.Close())
		if err != nil {
			return path, err
		}
		if current == runtimeRoot {
			break
		}
	}
	return path, nil
}

// MarkCheckpointInput rewrites provenance after archive extraction, before the
// daemon transfers the copy to its shim. Supplied archive markers are discarded.
func MarkCheckpointInput(ctx context.Context, path, target string) error {
	operation, owned, err := FromContext(ctx)
	if err != nil {
		return err
	}
	if !owned || operation.Kind != Restore || target == "" {
		return errdefs.ErrInvalidArgument
	}
	namespace, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Remove(checkpointInputOwnerFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	owner, err := root.OpenFile(checkpointInputOwnerFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	record := checkpointInputOwner{Operation: operation, Namespace: namespace, ContainerID: target}
	err = json.NewEncoder(owner).Encode(record)
	if err == nil {
		err = owner.Sync()
	}
	if err = errors.Join(err, owner.Close()); err != nil {
		return err
	}
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

// OwnsCheckpointInput distinguishes daemon-created input from caller paths.
func OwnsCheckpointInput(ctx context.Context, path, target string) (bool, error) {
	declared, err := CheckpointInput(ctx)
	if err != nil {
		return false, err
	}
	if declared == "" {
		return false, nil
	}
	if declared != path {
		return false, fmt.Errorf("restore input ownership does not match the task checkpoint path: %w", errdefs.ErrFailedPrecondition)
	}
	operation, owned, err := FromContext(ctx)
	if err != nil {
		return false, err
	}
	if !owned || operation.Kind != Restore {
		return false, nil
	}
	namespace, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return false, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, errdefs.ErrInvalidArgument
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return false, err
	}
	defer root.Close()
	marker, err := root.Open(checkpointInputOwnerFile)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer marker.Close()
	var owner checkpointInputOwner
	decoder := json.NewDecoder(io.LimitReader(marker, 4096))
	if err := decoder.Decode(&owner); err != nil {
		return false, err
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF {
		return false, errors.New("restore input ownership marker has trailing data")
	}
	if owner.Operation != operation || owner.Namespace != namespace || owner.ContainerID != target {
		return false, fmt.Errorf("restore input belongs to a different Pod operation or container: %w", errdefs.ErrFailedPrecondition)
	}
	return true, nil
}

// CleanupCheckpointInputs is called only after the backend completion barrier.
// The operation directory excludes supplied paths and other daemon roots.
func CleanupCheckpointInputs(ctx context.Context, runtimeRoot string, operation Operation) error {
	namespace, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return err
	}
	directory, err := checkpointInputDirectory(runtimeRoot, namespace, operation)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(directory); err != nil {
		return err
	}
	parent, err := os.Open(filepath.Dir(directory))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}
