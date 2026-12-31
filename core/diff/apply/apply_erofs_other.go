//go:build !linux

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

package apply

import (
	"context"
	"io"
	"io/fs"
)

// fsckErofs returns openErr: extracting EROFS images with fsck.erofs is only
// supported on Linux.
func fsckErofs(_ context.Context, _ io.ReaderAt, _ int64, openErr error) (fs.FS, func(), error) {
	return nil, nil, openErr
}
