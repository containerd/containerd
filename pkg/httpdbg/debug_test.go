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

package httpdbg

import (
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDebugTransportRoundTripBodyCloseOnEarlyErrors(t *testing.T) {
	t.Run("DumpRequestOut error closes non-nil body", func(t *testing.T) {
		readErr := errors.New("body read failed")
		body := &trackingReadCloser{readErr: readErr}

		req, err := http.NewRequest(http.MethodPost, "http://example.invalid/upload", body)
		require.NoError(t, err)

		var transportCalled bool
		tr := debugTransport{
			transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
				transportCalled = true
				return nil, errors.New("unexpected transport call")
			}),
			writer: io.Discard,
		}

		resp, err := tr.RoundTrip(req)
		assert.Nil(t, resp)
		assert.ErrorIs(t, err, readErr)
		assert.False(t, transportCalled)
		assert.True(t, body.closed)
	})
}

type trackingReadCloser struct {
	reader  io.Reader
	readErr error
	closed  bool
}

func (b *trackingReadCloser) Read(p []byte) (int, error) {
	if b.readErr != nil {
		return 0, b.readErr
	}
	if b.reader == nil {
		return 0, io.EOF
	}
	return b.reader.Read(p)
}

func (b *trackingReadCloser) Close() error {
	b.closed = true
	return nil
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
