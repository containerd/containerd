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

// Package unpackerr limits the information returned from snapshot and layer failures.
package unpackerr

import (
	"errors"
	"io/fs"
	"syscall"

	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"google.golang.org/grpc/status"
)

type failure struct {
	cause  error
	reason string
}

func (e *failure) Error() string { return e.reason }
func (e *failure) Unwrap() error { return e.cause }

// New keeps the cause for local inspection. Only return known reasons, since
// even the last component of a path can identify a host file.
func New(err error) error {
	return &failure{cause: err, reason: reason(err)}
}

func reason(err error) string {
	if class := errdefs.Resolve(err); class != errdefs.ErrUnknown {
		return class.Error()
	}
	switch {
	case errors.Is(err, fs.ErrPermission):
		return "permission denied"
	case errors.Is(err, fs.ErrNotExist):
		return "no such file or directory"
	case errors.Is(err, fs.ErrExist):
		return "file exists"
	case errors.Is(err, syscall.ENOTDIR):
		return "not a directory"
	case errors.Is(err, syscall.ENOSPC):
		return "no space left on device"
	case errors.Is(err, syscall.EROFS):
		return "read-only file system"
	default:
		return "unpack failed"
	}
}

// ToGRPC retains the status code of the entire error, including joined
// failures. errgrpc can serialize unwrapped causes into details, so omit
// details when the chain contains a summarized unpack failure.
func ToGRPC(err error) error {
	rpcErr := errgrpc.ToGRPC(err)
	if _, ok := errors.AsType[*failure](err); ok {
		return status.Error(status.Code(rpcErr), err.Error())
	}
	return rpcErr
}
