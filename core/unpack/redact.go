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

package unpack

import (
	"context"
	"regexp"
	"strings"

	"github.com/containerd/log"
)

// hostPathPattern matches absolute Unix paths embedded in error messages,
// such as the snapshotter's state directory below the daemon root or the
// bundle directory, which snapshotter and archive errors carry. Only a
// token that begins with "/" at a message boundary is treated as a path, so
// registry URLs, image digests and media types stay intact. Colons are
// allowed between path segments ("lowerdir=/a/fs:/b/fs"-style mount
// option lists) but a colon alone never starts a match, so "http://"
// still does not match. Relative paths and Windows-style paths are not
// matched, and paths that contain spaces or commas are only partially
// redacted: redaction is best-effort, and no delimiter marks where such a
// path ends.
var hostPathPattern = regexp.MustCompile("(^|[\\s\"'(\\[=<,])/[^\\s\"'`(){}\\[\\]:,]+(?::/[^\\s\"'`(){}\\[\\]:,]+)*")

// redactHostPaths returns msg with absolute filesystem paths replaced by a
// placeholder. The final path segment is kept: it is either the name of the
// layer entry the unpacker choked on (image content the client already
// knows, and the most useful thing in the message) or a daemon-internal
// file name, neither of which discloses the node's directory layout.
func redactHostPaths(msg string) string {
	return hostPathPattern.ReplaceAllStringFunc(msg, func(m string) string {
		i := strings.IndexByte(m, '/')
		if i < 0 {
			return m
		}
		boundary, path := m[:i], m[i:]
		return boundary + "[redacted]" + path[strings.LastIndexByte(path, '/'):]
	})
}

// redactedError wraps an error with a message that no longer contains
// node-local filesystem paths. The wrapped error remains reachable through
// Unwrap, so errors.Is, errors.As and errdefs classification keep working
// across the redaction.
type redactedError struct {
	err error
	msg string
}

func (e *redactedError) Error() string { return e.msg }

func (e *redactedError) Unwrap() error { return e.err }

// redactError wraps err so that node-local paths in its message are not
// disclosed to the client that requested the unpack (for example a CRI
// PullImage caller, whose errors surface in pod events). The unredacted
// error is logged for the node operator first. Errors whose message has no
// paths are returned unchanged.
func redactError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	msg := redactHostPaths(err.Error())
	if msg == err.Error() {
		return err
	}
	log.G(ctx).WithError(err).Warn("unpack error message contained host paths, returning a redacted error")
	return &redactedError{
		err: err,
		msg: msg,
	}
}
