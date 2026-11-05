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

// Package podoperation carries operation ownership across task transports.
package podoperation

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/containerd/errdefs"
	"github.com/containerd/ttrpc"
	"google.golang.org/grpc/metadata"
)

// Operation kinds have separate fences even when their IDs are equal.
const (
	Checkpoint  = "checkpoint"
	Restore     = "restore"
	idHeader    = "io.containerd.pod-operation.id"
	kindHeader  = "io.containerd.pod-operation.kind"
	inputHeader = "io.containerd.pod-operation.checkpoint-input"
)

// CompletionBarrierAnnotation advertises the optional task operation service.
// Sandbox checkpoint support is negotiated separately by the selected controller.
const CompletionBarrierAnnotation = "io.containerd.pod-operation.v1"

// Operation identifies immutable work within a manager's containerd namespace.
type Operation struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// Validate prevents incomplete identities from bypassing a durable fence.
func (o Operation) Validate() error {
	if (o.Kind != Checkpoint && o.Kind != Restore) || o.ID == "" || len(o.ID) > 128 {
		return fmt.Errorf("pod operation requires checkpoint/restore kind and an ID of at most 128 bytes: %w", errdefs.ErrInvalidArgument)
	}
	return nil
}

// With attaches the same identity to both supported task transports.
func With(ctx context.Context, kind, id string) context.Context {
	md, _ := ttrpc.GetMetadata(ctx)
	md = md.Clone()
	if md == nil {
		md = ttrpc.MD{}
	}
	md.Set(idHeader, id)
	md.Set(kindHeader, kind)
	ctx = ttrpc.WithMetadata(ctx, md)
	outgoing, _ := metadata.FromOutgoingContext(ctx)
	outgoing = outgoing.Copy()
	outgoing.Set(idHeader, id)
	outgoing.Set(kindHeader, kind)
	return metadata.NewOutgoingContext(ctx, outgoing)
}

// WithCheckpointInput transfers only a daemon-created restore input copy.
func WithCheckpointInput(ctx context.Context, path string) context.Context {
	md, _ := ttrpc.GetMetadata(ctx)
	md = md.Clone()
	if md == nil {
		md = ttrpc.MD{}
	}
	md.Set(inputHeader, path)
	ctx = ttrpc.WithMetadata(ctx, md)
	outgoing, _ := metadata.FromOutgoingContext(ctx)
	outgoing = outgoing.Copy()
	outgoing.Set(inputHeader, path)
	return metadata.NewOutgoingContext(ctx, outgoing)
}

// CheckpointInput rejects ambiguous ownership-transfer metadata.
func CheckpointInput(ctx context.Context) (string, error) {
	path := ""
	accept := func(values []string) error {
		if len(values) == 0 {
			return nil
		}
		if len(values) != 1 || !filepath.IsAbs(values[0]) || (path != "" && path != values[0]) {
			return fmt.Errorf("invalid restore input ownership metadata: %w", errdefs.ErrInvalidArgument)
		}
		path = values[0]
		return nil
	}
	if md, ok := ttrpc.GetMetadata(ctx); ok {
		if err := accept(md[inputHeader]); err != nil {
			return "", err
		}
	}
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if err := accept(md.Get(inputHeader)); err != nil {
			return "", err
		}
	}
	if md, ok := metadata.FromOutgoingContext(ctx); ok {
		if err := accept(md.Get(inputHeader)); err != nil {
			return "", err
		}
	}
	return path, nil
}

// FromContext rejects incomplete or conflicting identities across transports.
func FromContext(ctx context.Context) (Operation, bool, error) {
	var operation Operation
	present := false
	accept := func(ids, kinds []string) error {
		if len(ids) == 0 && len(kinds) == 0 {
			return nil
		}
		if len(ids) != 1 || len(kinds) != 1 {
			return fmt.Errorf("ambiguous Pod operation metadata: %w", errdefs.ErrInvalidArgument)
		}
		next := Operation{ID: ids[0], Kind: kinds[0]}
		if err := next.Validate(); err != nil {
			return err
		}
		if present && operation != next {
			return fmt.Errorf("conflicting Pod operation metadata: %w", errdefs.ErrInvalidArgument)
		}
		operation, present = next, true
		return nil
	}
	if md, ok := ttrpc.GetMetadata(ctx); ok {
		if err := accept(md[idHeader], md[kindHeader]); err != nil {
			return Operation{}, false, err
		}
	}
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if err := accept(md.Get(idHeader), md.Get(kindHeader)); err != nil {
			return Operation{}, false, err
		}
	}
	if md, ok := metadata.FromOutgoingContext(ctx); ok {
		if err := accept(md.Get(idHeader), md.Get(kindHeader)); err != nil {
			return Operation{}, false, err
		}
	}
	return operation, present, nil
}

// Forward copies an incoming identity to the next transport without losing
// unrelated namespace or tracing metadata.
func Forward(ctx context.Context) (context.Context, error) {
	operation, ok, err := FromContext(ctx)
	if err != nil || !ok {
		return ctx, err
	}
	ctx = With(ctx, operation.Kind, operation.ID)
	input, err := CheckpointInput(ctx)
	if err != nil {
		return nil, err
	}
	if input != "" {
		ctx = WithCheckpointInput(ctx, input)
	}
	return ctx, nil
}
