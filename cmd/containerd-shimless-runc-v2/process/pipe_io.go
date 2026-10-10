package process

/*
   Copyright The containerd Authors.
   Copyright (c) 2025 Huawei Technologies Co., Ltd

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

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"syscall"

	"github.com/containerd/go-runc"
	"github.com/containerd/log"
	"golang.org/x/sys/unix"

	"github.com/containerd/containerd/v2/pkg/stdio"
)

func newRuncPipeIO(uid, gid int, stdio stdio.Stdio, opts ...runc.IOOpt) (_ runc.IO, err error) {
	option := defaultIOOption()
	for _, o := range opts {
		o(option)
	}
	var (
		pipes          []io.Closer
		stdin          *pipe
		stdout, stderr *os.File
	)

	// cleanup in case of an error
	defer func() {
		if err != nil {
			for _, p := range pipes {
				if cerr := p.Close(); cerr != nil {
					log.L.WithError(cerr).Warn("failed to close pipe during cleanup")
				}
			}
		}
	}()

	if option.OpenStdin {
		if stdin, err = newPipe(); err != nil {
			return nil, err
		}

		pipes = append(pipes, stdin)
		if err = unix.Fchown(int(stdin.r.Fd()), uid, gid); err != nil {
			return nil, fmt.Errorf("failed to chown stdin: %w", err)
		}
	}

	if option.OpenStdout {
		stdout, err = openRWFifo(context.TODO(), stdio.Stdout, 0700)
		if err != nil {
			return nil, err
		}

		pipes = append(pipes, stdout)
		if err = unix.Fchown(int(stdout.Fd()), uid, gid); err != nil {
			return nil, fmt.Errorf("failed to chown stdout %w", err)
		}
	}

	if option.OpenStderr {
		stderr, err = openRWFifo(context.TODO(), stdio.Stderr, 0700)
		if err != nil {
			return nil, err
		}

		pipes = append(pipes, stderr)
		if err = unix.Fchown(int(stderr.Fd()), uid, gid); err != nil {
			return nil, fmt.Errorf("failed to chown stderr: %w", err)
		}
	}

	return &pipeIO{
		in:  stdin,
		out: stdout,
		err: stderr,
	}, nil
}

type pipeIO struct {
	in  *pipe
	out *os.File
	err *os.File
}

func (i *pipeIO) Stdin() io.WriteCloser {
	if i.in == nil {
		return nil
	}
	return i.in.w
}

func (i *pipeIO) Stdout() io.ReadCloser {
	if i.out == nil {
		return nil
	}
	return i.out
}

func (i *pipeIO) Stderr() io.ReadCloser {
	if i.err == nil {
		return nil
	}
	return i.err
}

func (i *pipeIO) Close() error {
	var err error
	for _, v := range []io.Closer{
		i.in,
		i.out,
		i.err,
	} {
		if !reflect.ValueOf(v).IsNil() {
			if cerr := v.Close(); cerr != nil && err == nil {
				err = cerr
			}
		}
	}
	return err
}

func (i *pipeIO) CloseAfterStart() error {
	for _, f := range []*os.File{
		i.out,
		i.err,
	} {
		if f != nil {
			if cerr := f.Close(); cerr != nil {
				log.L.WithError(cerr).Warn("failed to close pipe after start")
			}
		}
	}
	return nil
}

// Set sets the io to the exec.Cmd
func (i *pipeIO) Set(cmd *exec.Cmd) {
	if i.in != nil {
		cmd.Stdin = i.in.r
	}
	if i.out != nil {
		cmd.Stdout = i.out
	}
	if i.err != nil {
		cmd.Stderr = i.err
	}
}

func openRWFifo(ctx context.Context, fn string, perm os.FileMode) (*os.File, error) {
	if _, err := os.Stat(fn); err != nil {
		if os.IsNotExist(err) {
			if err := syscall.Mkfifo(fn, uint32(perm&os.ModePerm)); err != nil && !os.IsExist(err) {
				return nil, fmt.Errorf("error creating fifo %v: %w", fn, err)
			}
		} else {
			return nil, err
		}
	}
	return os.OpenFile(fn, syscall.O_RDWR, perm)
}

func defaultIOOption() *runc.IOOption {
	return &runc.IOOption{
		OpenStdin:  true,
		OpenStdout: true,
		OpenStderr: true,
	}
}
