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
	"context"
	"encoding/json"
	"fmt"

	"github.com/containerd/containerd/v2/core/metadata"
	"github.com/containerd/containerd/v2/pkg/identifiers"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"go.etcd.io/bbolt"
)

// TargetPolicy is trusted coordinator input, never derived from an unverified
// workload request. Prepared is an intent only, not snapshot ownership.
type TargetPolicy struct {
	Namespace string `json:"namespace"`
	PodUID    string `json:"pod_uid"`
	Attempt   uint32 `json:"attempt"`
	SandboxID string `json:"sandbox_id"`
	Digest    string `json:"digest"`
}

type Prepared struct {
	Version      int          `json:"version"`
	Policy       TargetPolicy `json:"policy"`
	WorkloadName string       `json:"workload_name,omitempty"`
	Role         string       `json:"role,omitempty"`
	WorkloadID   string       `json:"workload_id,omitempty"`
}

// Sessions persists restore intent after target sandbox metadata exists and binds
// the first workload identity atomically during CRI CreateContainer.
type Sessions struct {
	DB   *metadata.DB
	Root string
}

const sessionVersion = 1

var sessionsBucket = []byte("cri-vm-restore-sessions-v1")

func (s *Sessions) Prepare(ctx context.Context, p TargetPolicy) (Prepared, error) {
	if err := s.validate(ctx, p); err != nil {
		return Prepared{}, err
	}
	if _, err := Resolve(s.Root, p.Digest); err != nil { //nolint:staticcheck // non-Linux resolver stub always reports unavailable
		return Prepared{}, err
	}

	prepared := Prepared{Version: sessionVersion, Policy: p}
	if err := s.DB.Update(func(tx *bbolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists(sessionsBucket)
		if err != nil {
			return err
		}
		key := []byte(p.SandboxID)
		if raw := bucket.Get(key); raw != nil {
			return decodeMatchingSession(raw, prepared, &prepared)
		}
		raw, err := json.Marshal(prepared)
		if err != nil {
			return err
		}
		return bucket.Put(key, raw)
	}); err != nil {
		return Prepared{}, fmt.Errorf("prepare restore session: %w", err)
	}
	return prepared, nil
}

func (s *Sessions) Bind(ctx context.Context, p TargetPolicy, name, role, cid string) (Prepared, error) {
	if err := s.validate(ctx, p); err != nil {
		return Prepared{}, err
	}
	if name == "" || role != "workload" || identifiers.Validate(cid) != nil {
		return Prepared{}, fmt.Errorf("invalid restore workload binding: %w", errdefs.ErrInvalidArgument)
	}

	bound := Prepared{Version: sessionVersion, Policy: p, WorkloadName: name, Role: role, WorkloadID: cid}
	if err := s.DB.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(sessionsBucket)
		if bucket == nil {
			return fmt.Errorf("restore session is not prepared: %w", errdefs.ErrFailedPrecondition)
		}
		key := []byte(p.SandboxID)
		raw := bucket.Get(key)
		if raw == nil {
			return fmt.Errorf("restore session is not prepared: %w", errdefs.ErrFailedPrecondition)
		}
		var stored Prepared
		if err := decodeMatchingSession(raw, Prepared{Version: sessionVersion, Policy: p}, &stored); err != nil {
			return err
		}
		if stored.WorkloadID != "" {
			if stored.WorkloadName != name || stored.Role != role || stored.WorkloadID != cid {
				return fmt.Errorf("restore workload is already bound: %w", errdefs.ErrAlreadyExists)
			}
			bound = stored
			return nil
		}
		encoded, err := json.Marshal(bound)
		if err != nil {
			return err
		}
		return bucket.Put(key, encoded)
	}); err != nil {
		return Prepared{}, fmt.Errorf("bind restore session: %w", err)
	}
	return bound, nil
}

// RequireBound returns the exact persisted workload binding only when the
// authoritative policy, role, and current container identity all match.
func (s *Sessions) RequireBound(ctx context.Context, p TargetPolicy, containerID string) (Prepared, error) {
	if err := s.validate(ctx, p); err != nil {
		return Prepared{}, err
	}
	if identifiers.Validate(containerID) != nil {
		return Prepared{}, fmt.Errorf("invalid restore workload identity: %w", errdefs.ErrInvalidArgument)
	}

	var stored Prepared
	if err := s.DB.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(sessionsBucket)
		if bucket == nil {
			return fmt.Errorf("restore session is not prepared: %w", errdefs.ErrFailedPrecondition)
		}
		raw := bucket.Get([]byte(p.SandboxID))
		if raw == nil {
			return fmt.Errorf("restore session is not prepared: %w", errdefs.ErrFailedPrecondition)
		}
		if err := decodeMatchingSession(raw, Prepared{Version: sessionVersion, Policy: p}, &stored); err != nil {
			return err
		}
		if stored.Role != "workload" || stored.WorkloadID != containerID {
			return fmt.Errorf("restore session is not bound to workload: %w", errdefs.ErrFailedPrecondition)
		}
		return nil
	}); err != nil {
		return Prepared{}, fmt.Errorf("require bound restore session: %w", err)
	}
	return stored, nil
}

func (s *Sessions) validate(ctx context.Context, p TargetPolicy) error {
	if s == nil || s.DB == nil {
		return fmt.Errorf("restore session store unavailable: %w", errdefs.ErrFailedPrecondition)
	}
	ns, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return err
	}
	if p.Namespace != ns || p.PodUID == "" ||
		identifiers.Validate(p.SandboxID) != nil || !digestPattern.MatchString(p.Digest) {
		return fmt.Errorf("invalid restore target policy: %w", errdefs.ErrInvalidArgument)
	}
	if _, err := metadata.NewSandboxStore(s.DB).Get(ctx, p.SandboxID); err != nil {
		if errdefs.IsNotFound(err) {
			return fmt.Errorf("restore target sandbox unavailable: %w", errdefs.ErrFailedPrecondition)
		}
		return fmt.Errorf("read restore target sandbox: %w", err)
	}
	return nil
}

func (s *Sessions) Unbind(ctx context.Context, p TargetPolicy, cid string) error {
	if s == nil || s.DB == nil || identifiers.Validate(cid) != nil {
		return fmt.Errorf("invalid restore session rollback: %w", errdefs.ErrInvalidArgument)
	}
	ns, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return err
	}
	if p.Namespace != ns {
		return fmt.Errorf("invalid restore target namespace: %w", errdefs.ErrInvalidArgument)
	}
	if err := s.DB.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(sessionsBucket)
		if bucket == nil {
			return nil
		}
		key := []byte(p.SandboxID)
		raw := bucket.Get(key)
		if raw == nil {
			return nil
		}
		var stored Prepared
		if err := decodeMatchingSession(raw, Prepared{Version: sessionVersion, Policy: p}, &stored); err != nil {
			return err
		}
		if stored.WorkloadID != cid {
			return fmt.Errorf("restore session belongs to another workload: %w", errdefs.ErrFailedPrecondition)
		}
		stored.WorkloadName = ""
		stored.Role = ""
		stored.WorkloadID = ""
		encoded, err := json.Marshal(stored)
		if err != nil {
			return err
		}
		return bucket.Put(key, encoded)
	}); err != nil {
		return fmt.Errorf("unbind restore session: %w", err)
	}
	return nil
}

func (s *Sessions) Delete(ctx context.Context, p TargetPolicy, cid string) error {
	if s == nil || s.DB == nil {
		return fmt.Errorf("restore session store unavailable: %w", errdefs.ErrFailedPrecondition)
	}
	ns, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return err
	}
	if p.Namespace != ns {
		return fmt.Errorf("invalid restore target namespace: %w", errdefs.ErrInvalidArgument)
	}
	if err := s.DB.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(sessionsBucket)
		if bucket == nil {
			return nil
		}
		key := []byte(p.SandboxID)
		raw := bucket.Get(key)
		if raw == nil {
			return nil
		}
		var stored Prepared
		if err := decodeMatchingSession(raw, Prepared{Version: sessionVersion, Policy: p}, &stored); err != nil {
			return err
		}
		if cid != "" && stored.WorkloadID != cid {
			return fmt.Errorf("restore session belongs to another workload: %w", errdefs.ErrFailedPrecondition)
		}
		return bucket.Delete(key)
	}); err != nil {
		return fmt.Errorf("delete restore session: %w", err)
	}
	return nil
}

func decodeMatchingSession(raw []byte, expected Prepared, result *Prepared) error {
	var stored Prepared
	if err := json.Unmarshal(raw, &stored); err != nil {
		return fmt.Errorf("invalid persisted restore session: %w", errdefs.ErrFailedPrecondition)
	}
	if stored.Version != sessionVersion || stored.Policy != expected.Policy {
		return fmt.Errorf("restore session conflicts with target policy: %w", errdefs.ErrAlreadyExists)
	}
	if expected.WorkloadID != "" && stored.WorkloadID != "" && stored.WorkloadID != expected.WorkloadID {
		return fmt.Errorf("restore workload binding conflicts: %w", errdefs.ErrAlreadyExists)
	}
	*result = stored
	return nil
}
