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

package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/remotes"
	"github.com/containerd/containerd/v2/pkg/reference"
	"github.com/containerd/errdefs"
	"github.com/containerd/log/logtest"
	"github.com/opencontainers/go-digest"
	ocispecv "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Fetch can also copy local content to a pusher-backed ingester, as BuildKit's
// registry cache exporter does. The source must remain seekable after EOF so
// content.Copy can replay it when the push writer returns content.ErrReset.
func TestFetchPushRetryAfterEOF(t *testing.T) {
	for _, size := range []int{128, 2 << 20} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			payload := bytes.Repeat([]byte("x"), size)
			desc := ocispec.Descriptor{
				MediaType: ocispec.MediaTypeImageLayer,
				Digest:    digest.FromBytes(payload),
				Size:      int64(len(payload)),
			}
			path := filepath.Join(t.TempDir(), "layer")
			require.NoError(t, os.WriteFile(path, payload, 0600))
			var attempts atomic.Int32
			registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPost:
					w.Header().Set("Location", "/v2/cache/blobs/uploads/test")
					w.WriteHeader(http.StatusAccepted)
				case http.MethodPut:
					body, err := io.ReadAll(r.Body)
					if !assert.NoError(t, err) || !assert.Equal(t, payload, body) {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if attempts.Add(1) == 1 {
						w.WriteHeader(http.StatusRequestTimeout)
						return
					}
					w.Header().Set("Docker-Content-Digest", desc.Digest.String())
					w.WriteHeader(http.StatusCreated)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer registry.Close()
			resolver := NewResolver(ResolverOptions{PlainHTTP: true})
			pusher, err := resolver.Pusher(ctx, strings.TrimPrefix(registry.URL, "http://")+"/cache:latest")
			require.NoError(t, err)
			ingester, ok := pusher.(content.Ingester)
			require.True(t, ok)
			fetcher := remotes.FetcherFunc(func(context.Context, ocispec.Descriptor) (io.ReadCloser, error) {
				return os.Open(path)
			})
			require.NoError(t, remotes.Fetch(ctx, ingester, fetcher, desc))
			require.EqualValues(t, 2, attempts.Load())
		})
	}
}

func TestGetManifestPath(t *testing.T) {
	for _, tc := range []struct {
		object   string
		dgst     digest.Digest
		expected []string
	}{
		{
			object:   "foo",
			dgst:     "bar",
			expected: []string{"manifests", "foo"},
		},
		{
			object:   "foo@bar",
			dgst:     "bar",
			expected: []string{"manifests", "foo"},
		},
		{
			object:   "foo@bar",
			dgst:     "foobar",
			expected: []string{"manifests", "foobar"},
		},
	} {
		if got := getManifestPath(tc.object, tc.dgst); !reflect.DeepEqual(got, tc.expected) {
			t.Fatalf("expected %v, but got %v", tc.expected, got)
		}
	}
}

// TestPusherErrClosedRetry tests if retrying work when error occurred on close.
func TestPusherErrClosedRetry(t *testing.T) {
	ctx := context.Background()

	p, reg, _, done := samplePusher(t)
	defer done()

	layerContent := []byte("test")
	reg.uploadable = false
	if err := tryUpload(ctx, t, p, layerContent); err == nil {
		t.Errorf("upload should fail but succeeded")
	}

	// retry
	reg.uploadable = true
	if err := tryUpload(ctx, t, p, layerContent); err != nil {
		t.Errorf("upload should succeed but got %v", err)
	}
}
func TestPusherCustomNamespace(t *testing.T) {
	ctx := context.Background()
	p, reg, _, done := samplePusher(t)
	defer done()

	reg.uploadable = true
	reg.putHandlerFunc = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/upload" {
			reg.lastPutQueryParams = r.URL.Query()
		}
		return false
	}

	assert.Nil(t, tryUpload(ctx, t, p, []byte("test")))
	assert.Equal(t, samplePusherHostname, reg.lastPutQueryParams.Get("ns"))
	assert.NotEmpty(t, reg.lastPutQueryParams.Get("digest"))
}

func TestPusherAcceptsMissingDigestHeader(t *testing.T) {
	ctx := context.Background()

	p, reg, _, done := samplePusher(t)
	defer done()
	reg.omitDigestHdr = true
	reg.uploadable = true
	layerContent := []byte("test")

	if err := tryUpload(ctx, t, p, layerContent); err != nil {
		t.Errorf("upload should succeed but got %v", err)
	}
}

func TestPusherHTTPFallback(t *testing.T) {
	ctx := logtest.WithT(context.Background(), t)

	p, reg, _, done := samplePusher(t)
	defer done()

	reg.uploadable = true
	reg.username = "testuser"
	reg.secret = "testsecret"
	reg.locationPrefix = p.hosts[0].Scheme + "://" + p.hosts[0].Host

	p.hosts[0].Scheme = "https"
	client := p.hosts[0].Client
	if client == nil {
		clientC := *http.DefaultClient
		client = &clientC
	}
	if client.Transport == nil {
		client.Transport = http.DefaultTransport
	}
	client.Transport = NewHTTPFallback(client.Transport)
	p.hosts[0].Client = client
	phost := p.hosts[0].Host
	p.hosts[0].Authorizer = NewDockerAuthorizer(WithAuthCreds(func(host string) (string, string, error) {
		if host == phost {
			return "testuser", "testsecret", nil
		}
		return "", "", nil
	}))

	layerContent := []byte("test")
	if err := tryUpload(ctx, t, p, layerContent); err != nil {
		t.Errorf("upload failed: %v", err)
	}
}

// TestPusherErrReset tests the push method if the request needs to be retried
// i.e when ErrReset occurs
func TestPusherErrReset(t *testing.T) {
	p, reg, _, done := samplePusher(t)
	defer done()

	p.object = "latest@sha256:55d31f3af94c797b65b310569803cacc1c9f4a34bf61afcdc8138f89345c8308"

	reg.uploadable = true
	reg.putHandlerFunc = func() func(w http.ResponseWriter, r *http.Request) bool {
		// sets whether the request should timeout so that a reset error can occur and
		// request will be retried
		shouldTimeout := true
		return func(w http.ResponseWriter, r *http.Request) bool {
			if shouldTimeout {
				shouldTimeout = !shouldTimeout
				w.WriteHeader(http.StatusRequestTimeout)
				return true
			}
			return false
		}
	}()

	ct := []byte("manifest-content")

	desc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(ct),
		Size:      int64(len(ct)),
	}

	w, err := p.push(context.Background(), desc, remotes.MakeRefKey(context.Background(), desc), false)
	assert.NoError(t, err)

	// first push should fail with ErrReset
	_, err = w.Write(ct)
	assert.NoError(t, err)
	err = w.Commit(context.Background(), desc.Size, desc.Digest)
	assert.Equal(t, content.ErrReset, err)

	// second push should succeed
	_, err = w.Write(ct)
	assert.NoError(t, err)
	err = w.Commit(context.Background(), desc.Size, desc.Digest)
	assert.NoError(t, err)
}

func TestPusherInvalidAuthorizationOnMount(t *testing.T) {
	t.Parallel()
	// Simulate trying to mount a private repo that we cannot access to

	isCrossRepoMount := func(r *http.Request) bool {
		return r.URL.Query().Get("mount") != ""
	}

	testCases := []struct {
		name  string
		setup func(t *testing.T, p *dockerPusher, reg *uploadableMockRegistry, triggered func())
	}{
		{
			name: "Authorizer.Authorize error",
			setup: func(t *testing.T, p *dockerPusher, _ *uploadableMockRegistry, triggered func()) {
				p.hosts[0].Authorizer = &mockAuthorizer{
					authorize: func(ctx context.Context, r *http.Request) error {
						// When trying to authorize the request to mount, return an error
						// to force a fallback
						if isCrossRepoMount(r) {
							triggered()
							return ErrInvalidAuthorization
						}
						return nil
					},
				}
			},
		},
		{
			name: "Authorizer.AddResponses error",
			setup: func(t *testing.T, p *dockerPusher, reg *uploadableMockRegistry, triggered func()) {

				reg.defaultHandlerFunc = func(w http.ResponseWriter, r *http.Request) bool {
					if isCrossRepoMount(r) && r.Header.Get("Authorization") == "" {
						w.Header().Set("WWW-Authenticate", "Bearer realm=localhost")
						w.WriteHeader(http.StatusUnauthorized)
						return true
					}
					return false
				}

				var allResp []*http.Response
				var mu sync.Mutex
				p.hosts[0].Authorizer = &mockAuthorizer{
					authorize: func(ctc context.Context, r *http.Request) error {
						mu.Lock()
						defer mu.Unlock()
						hasFirstResp := slices.ContainsFunc(allResp, func(resp *http.Response) bool {
							return resp.Request.URL.String() == r.URL.String()
						})
						if hasFirstResp {
							r.Header.Add("Authorization", "Bearer test")
						}
						return nil
					},
					addResponses: func(ctx context.Context, resp []*http.Response) error {
						mu.Lock()
						defer mu.Unlock()
						// When trying to add a response to the request to mount, return an error
						// to force a fallback
						allResp = append(allResp, resp...)
						last := resp[len(resp)-1]
						if isCrossRepoMount(last.Request) {
							triggered()
							return ErrInvalidAuthorization
						}
						return nil
					},
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			//t.Parallel()

			p, reg, _, done := samplePusher(t)
			defer done()

			var triggered atomic.Bool

			p.object = "layer@sha256:9f7d2a1b5c8d6eeadfbb8e786ce21958a1b6cc0b7c263c9d3e4eaf6f24c3a1bd"

			reg.uploadable = true
			tc.setup(t, &p, reg, func() { triggered.Store(true) })

			ct := []byte("layer-bytes")

			desc := ocispec.Descriptor{
				MediaType: ocispec.MediaTypeImageLayer,
				Digest:    digest.FromBytes(ct),
				Size:      int64(len(ct)),
				Annotations: map[string]string{
					distributionSourceLabelKey(samplePusherHostname): samplePusherHostname + "/anotherrepository:latest",
				},
			}

			w, err := p.push(context.Background(), desc, remotes.MakeRefKey(context.Background(), desc), false)
			require.NoError(t, err)

			_, err = w.Write(ct)
			assert.NoError(t, err)
			err = w.Commit(context.Background(), desc.Size, desc.Digest)
			assert.NoError(t, err)

			assert.True(t, triggered.Load(), "error return was not triggered")
		})
	}
}

type mockAuthorizer struct {
	authorize    func(ctx context.Context, r *http.Request) error
	addResponses func(ctx context.Context, resp []*http.Response) error
}

func (a *mockAuthorizer) Authorize(ctx context.Context, r *http.Request) error {
	if a.authorize == nil {
		return nil
	}
	return a.authorize(ctx, r)
}

func (a *mockAuthorizer) AddResponses(ctx context.Context, resp []*http.Response) error {
	if a.addResponses == nil {
		return nil
	}
	return a.addResponses(ctx, resp)
}

func tryUpload(ctx context.Context, t *testing.T, p dockerPusher, layerContent []byte) error {
	desc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayerGzip,
		Digest:    digest.FromBytes(layerContent),
		Size:      int64(len(layerContent)),
	}
	cw, err := p.Writer(ctx, content.WithRef("test-1"), content.WithDescriptor(desc))
	if err != nil {
		return err
	}
	defer cw.Close()
	if err := content.Copy(ctx, cw, bytes.NewReader(layerContent), int64(len(layerContent)), desc.Digest); err != nil {
		return err
	}

	cContent, err := json.Marshal(ocispec.Image{})
	if err != nil {
		return err
	}
	cdesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    digest.FromBytes(cContent),
		Size:      int64(len(cContent)),
	}
	cwc, err := p.Writer(ctx, content.WithRef("test-1-c"), content.WithDescriptor(cdesc))
	if err != nil {
		return err
	}
	defer cwc.Close()
	if _, err := cwc.Write(cContent); err != nil {
		return err
	}
	if err := content.Copy(ctx, cwc, bytes.NewReader(cContent), int64(len(cContent)), cdesc.Digest); err != nil {
		return err
	}

	m := ocispec.Manifest{
		Versioned: ocispecv.Versioned{SchemaVersion: 1},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    cdesc,
		Layers:    []ocispec.Descriptor{desc},
	}
	mContent, err := json.Marshal(m)
	if err != nil {
		return err
	}
	mdesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(mContent),
		Size:      int64(len(mContent)),
	}
	cwm, err := p.Writer(ctx, content.WithRef("test-1-m"), content.WithDescriptor(mdesc))
	if err != nil {
		return err
	}
	defer cwm.Close()
	if err := content.Copy(ctx, cwm, bytes.NewReader(mContent), int64(len(mContent)), mdesc.Digest); err != nil {
		return err
	}
	return nil
}

const (
	samplePusherHostname = "example.com"
	samplePusherLocator  = samplePusherHostname + "/samplerepository:latest"
)

func samplePusher(t *testing.T) (dockerPusher, *uploadableMockRegistry, StatusTrackLocker, func()) {
	reg := &uploadableMockRegistry{
		availableContents: make([]string, 0),
	}
	s := httptest.NewServer(reg)
	u, err := url.Parse(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	tracker := NewInMemoryTracker()
	return dockerPusher{
		dockerBase: &dockerBase{
			refspec: reference.Spec{
				Locator: samplePusherLocator,
			},
			repository: "samplerepository",
			hosts: []RegistryHost{
				{
					Client:       s.Client(),
					Host:         u.Host,
					Scheme:       u.Scheme,
					Path:         u.Path,
					Capabilities: HostCapabilityPush | HostCapabilityResolve,
				},
			},
		},
		object:  "latest",
		tracker: tracker,
	}, reg, tracker, s.Close
}

var manifestRegexp = regexp.MustCompile(`/([a-z0-9]+)/manifests/(.*)`)
var blobUploadRegexp = regexp.MustCompile(`/([a-z0-9]+)/blobs/uploads/(.*)`)

// uploadableMockRegistry provides minimal registry APIs which are enough to serve requests from dockerPusher.
type uploadableMockRegistry struct {
	availableContents  []string
	uploadable         bool
	omitDigestHdr      bool
	putHandlerFunc     func(w http.ResponseWriter, r *http.Request) bool
	defaultHandlerFunc func(w http.ResponseWriter, r *http.Request) bool
	locationPrefix     string
	username           string
	secret             string
	lastPutQueryParams url.Values // Track query params from last PUT request
}

func (u *uploadableMockRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if u.secret != "" {
		user, pass, ok := r.BasicAuth()
		if !ok || user != u.username || pass != u.secret {
			w.Header().Add("WWW-Authenticate", "basic realm=test")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}
	if r.Method == http.MethodPut && u.putHandlerFunc != nil {
		// if true return the response without calling default handler
		if u.putHandlerFunc(w, r) {
			return
		}
	}
	if u.defaultHandlerFunc != nil && u.defaultHandlerFunc(w, r) {
		return
	}
	u.defaultHandler(w, r)
}

func (u *uploadableMockRegistry) defaultHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		if matches := blobUploadRegexp.FindStringSubmatch(r.URL.Path); len(matches) != 0 {
			if u.uploadable {
				w.Header().Set("Location", u.locationPrefix+"/upload")
			} else {
				w.Header().Set("Location", u.locationPrefix+"/cannotupload")
			}

			dgstr := digest.Canonical.Digester()

			if _, err := io.Copy(dgstr.Hash(), r.Body); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}

			query := r.URL.Query()
			if query.Has("mount") && query.Get("from") == "always-mount" {
				if !u.omitDigestHdr {
					w.Header().Set("Docker-Content-Digest", dgstr.Digest().String())
				}
				w.WriteHeader(http.StatusCreated)
				return
			}

			u.availableContents = append(u.availableContents, dgstr.Digest().String())
			w.WriteHeader(http.StatusAccepted)
			return
		}
	} else if r.Method == http.MethodPut {
		mfstMatches := manifestRegexp.FindStringSubmatch(r.URL.Path)
		if len(mfstMatches) != 0 || strings.HasPrefix(r.URL.Path, "/upload") {
			dgstr := digest.Canonical.Digester()
			if _, err := io.Copy(dgstr.Hash(), r.Body); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			u.availableContents = append(u.availableContents, dgstr.Digest().String())
			if !u.omitDigestHdr {
				w.Header().Set("Docker-Content-Digest", dgstr.Digest().String())
			}
			w.WriteHeader(http.StatusCreated)
			return
		} else if r.URL.Path == "/cannotupload" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	} else if r.Method == http.MethodHead {
		var content string
		// check for both manifest and blob paths
		if manifestMatch := manifestRegexp.FindStringSubmatch(r.URL.Path); len(manifestMatch) == 3 {
			content = manifestMatch[2]
		} else if blobMatch := blobUploadRegexp.FindStringSubmatch(r.URL.Path); len(blobMatch) == 3 {
			content = blobMatch[2]
		}
		// if content is not found or if the path is not manifest or blob
		// we return 404
		if u.isContentAlreadyExist(content) {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
		return
	}
	fmt.Println(r)
	w.WriteHeader(http.StatusNotFound)
}

// checks if the content is already present in the registry
func (u *uploadableMockRegistry) isContentAlreadyExist(c string) bool {
	return slices.Contains(u.availableContents, c)
}

func Test_dockerPusher_push(t *testing.T) {

	p, reg, tracker, done := samplePusher(t)
	defer done()

	reg.uploadable = true

	manifestContent := []byte("manifest-content")
	manifestContentDigest := digest.FromBytes(manifestContent)
	layerContent := []byte("layer-content")
	layerContentDigest := digest.FromBytes(layerContent)

	// using a random object here
	baseObject := "latest@sha256:55d31f3af94c797b65b310569803cacc1c9f4a34bf61afcdc8138f89345c8308"

	type args struct {
		content           []byte
		mediatype         string
		ref               string
		unavailableOnFail bool
		annotations       map[string]string
	}
	tests := []struct {
		name             string
		dp               dockerPusher
		dockerBaseObject string
		args             args
		checkerFunc      func(writer *pushWriter) bool
		wantErr          error
		wantStatus       *PushStatus
	}{
		{
			name:             "when a manifest is pushed",
			dp:               p,
			dockerBaseObject: baseObject,
			args: args{
				content:           manifestContent,
				mediatype:         ocispec.MediaTypeImageManifest,
				ref:               fmt.Sprintf("manifest-%s", manifestContentDigest.String()),
				unavailableOnFail: false,
			},
			checkerFunc: func(writer *pushWriter) bool {
				select {
				case resp := <-writer.respC:
					// 201 should be the response code when uploading a new manifest
					return resp.StatusCode == http.StatusCreated
				case <-writer.errC:
					return false
				}
			},
			wantErr: nil,
		},
		{
			name:             "trying to push content that already exists",
			dp:               p,
			dockerBaseObject: baseObject,
			args: args{
				content:           manifestContent,
				mediatype:         ocispec.MediaTypeImageManifest,
				ref:               fmt.Sprintf("manifest-%s", manifestContentDigest.String()),
				unavailableOnFail: false,
			},
			wantErr: fmt.Errorf("content %v on remote: %w", digest.FromBytes(manifestContent), errdefs.ErrAlreadyExists),
			wantStatus: &PushStatus{
				Exists:      true,
				MountedFrom: "",
			},
		},
		{
			name: "success cross-repo mount a blob layer",
			dp:   p,
			// Not needed to set the base object as it is used to generate path only in case of manifests
			// dockerBaseObject:
			args: args{
				content:           layerContent,
				mediatype:         ocispec.MediaTypeImageLayer,
				ref:               fmt.Sprintf("layer2-%s", layerContentDigest.String()),
				unavailableOnFail: false,
				annotations: map[string]string{
					distributionSourceLabelKey("example.com"): "always-mount",
				},
			},
			checkerFunc: func(writer *pushWriter) bool {
				select {
				case resp := <-writer.respC:
					// 201 should be the response code when uploading a new blob
					return resp.StatusCode == http.StatusCreated
				case <-writer.errC:
					return false
				}
			},
			wantErr: fmt.Errorf("content %v on remote: %w", digest.FromBytes(layerContent), errdefs.ErrAlreadyExists),
			wantStatus: &PushStatus{
				MountedFrom: "example.com/always-mount",
				Exists:      false,
			},
		},
		{
			name: "failed to cross-repo mount a blob layer",
			dp:   p,
			// Not needed to set the base object as it is used to generate path only in case of manifests
			// dockerBaseObject:
			args: args{
				content:           layerContent,
				mediatype:         ocispec.MediaTypeImageLayer,
				ref:               fmt.Sprintf("layer3-%s", layerContentDigest.String()),
				unavailableOnFail: false,
				annotations: map[string]string{
					distributionSourceLabelKey("example.com"): "never-mount",
				},
			},
			checkerFunc: func(writer *pushWriter) bool {
				select {
				case resp := <-writer.respC:
					// 201 should be the response code when uploading a new blob
					return resp.StatusCode == http.StatusCreated
				case <-writer.errC:
					return false
				}
			},
			wantErr: nil,
			wantStatus: &PushStatus{
				MountedFrom: "",
				Exists:      false,
			},
		},
		{
			name: "trying to push a blob layer",
			dp:   p,
			// Not needed to set the base object as it is used to generate path only in case of manifests
			// dockerBaseObject:
			args: args{
				content:           layerContent,
				mediatype:         ocispec.MediaTypeImageLayer,
				ref:               fmt.Sprintf("layer-%s", layerContentDigest.String()),
				unavailableOnFail: false,
			},
			checkerFunc: func(writer *pushWriter) bool {
				select {
				case resp := <-writer.respC:
					// 201 should be the response code when uploading a new blob
					return resp.StatusCode == http.StatusCreated
				case <-writer.errC:
					return false
				}
			},
			wantErr: nil,
			wantStatus: &PushStatus{
				MountedFrom: "",
				Exists:      false,
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			desc := ocispec.Descriptor{
				MediaType:   test.args.mediatype,
				Digest:      digest.FromBytes(test.args.content),
				Size:        int64(len(test.args.content)),
				Annotations: test.args.annotations,
			}

			test.dp.object = test.dockerBaseObject

			got, err := test.dp.push(context.Background(), desc, test.args.ref, test.args.unavailableOnFail)

			assert.Equal(t, test.wantErr, err)

			if test.wantStatus != nil {
				status, err := tracker.GetStatus(test.args.ref)
				assert.NoError(t, err)
				assert.Equal(t, *test.wantStatus, status.PushStatus)
			}

			// if an error is expected, further comparisons are not required.
			if test.wantErr != nil {
				return
			}

			// write the content to the writer, this will be done when a Read() is called on the body of the request
			got.Write(test.args.content)

			pw, ok := got.(*pushWriter)
			if !ok {
				assert.Errorf(t, errors.New("unable to cast content.Writer to pushWriter"), "got %v instead of pushwriter", got)
			}

			// test whether a proper response has been received after the push operation
			assert.True(t, test.checkerFunc(pw))

		})
	}
}

func TestPusherForbiddenGETFallbackForErrorBody(t *testing.T) {
	// When the existence-check HEAD returns 403, the pusher should issue
	// a follow-up GET to retrieve the registry's error body for diagnostics.
	const errorMessage = "encryption key is disabled"

	p, reg, _, done := samplePusher(t)
	defer done()

	reg.defaultHandlerFunc = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.URL.Path, "/manifests/") || strings.Contains(r.URL.Path, "/blobs/sha256:") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			if r.Method == http.MethodGet {
				w.Write([]byte(fmt.Sprintf(`{"errors":[{"code":"DENIED","message":"%s"}]}`, errorMessage)))
			}
			// HEAD: no body
			return true
		}
		return false
	}

	ctx := context.Background()
	desc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromString("test-manifest"),
		Size:      100,
	}

	_, err := p.push(ctx, desc, "test-ref", true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), errorMessage,
		"expected registry error body from GET fallback")
	assert.Contains(t, err.Error(), "403")
}

func TestPusherForbiddenGETFallbackProxy(t *testing.T) {
	// When the pusher is configured as a proxy (Host != image hostname),
	// the GET fallback must include the ?ns= query parameter so the proxy
	// can route the request to the correct upstream registry.
	const errorMessage = "encryption key is disabled"

	var gotNsParam string

	p, reg, _, done := samplePusher(t)
	defer done()

	reg.defaultHandlerFunc = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.URL.Path, "/manifests/") || strings.Contains(r.URL.Path, "/blobs/sha256:") {
			if r.Method == http.MethodGet {
				gotNsParam = r.URL.Query().Get("ns")
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			if r.Method == http.MethodGet {
				w.Write([]byte(fmt.Sprintf(`{"errors":[{"code":"DENIED","message":"%s"}]}`, errorMessage)))
			}
			return true
		}
		return false
	}

	ctx := context.Background()
	desc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromString("test-manifest"),
		Size:      100,
	}

	_, err := p.push(ctx, desc, "test-ref", true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), errorMessage)
	assert.Equal(t, samplePusherHostname, gotNsParam,
		"GET fallback on proxy must include ?ns= query parameter")
}

// If authorizing the upload request fails, the request is never sent and
// nobody reads the body pipe. A pending Write must be unblocked with the
// authorization error instead of staying stuck forever.
func TestPusherAuthorizeFailureUnblocksWrite(t *testing.T) {
	p, reg, _, done := samplePusher(t)
	defer done()

	// Authorization of the upload PUT fails, like a bearer token refresh that
	// fails or is cancelled after the upload was initiated.
	authErr := errors.New("token fetch failed")
	bodyCh := make(chan io.ReadCloser, 1)
	p.hosts[0].Authorizer = &mockAuthorizer{
		authorize: func(_ context.Context, r *http.Request) error {
			if r.Method != http.MethodPut {
				return nil
			}
			bodyCh <- r.Body
			return authErr
		},
	}
	reg.uploadable = true

	ct := []byte("layer-content")
	desc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    digest.FromBytes(ct),
		Size:      int64(len(ct)),
	}

	w, err := p.push(t.Context(), desc, remotes.MakeRefKey(t.Context(), desc), false)
	require.NoError(t, err)

	errCh := make(chan error, 1)
	go func() {
		_, err := w.Write(ct)
		errCh <- err
	}()

	select {
	case err := <-errCh:
		require.ErrorIs(t, err, authErr)
	case <-time.After(5 * time.Second):
		// Release the blocked Write so it does not outlive the test.
		(<-bodyCh).Close()
		<-errCh
		t.Fatal("Write is blocked after the upload request failed to authorize")
	}
	require.NoError(t, w.Close())
}

// Close() before any Write() must release the upload request body, otherwise
// the request (and its connection goroutines) leak.
func TestPusherCloseBeforeWrite(t *testing.T) {
	p, reg, _, done := samplePusher(t)
	defer done()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	reg.uploadable = true
	putSeen := make(chan struct{})
	bodyDone := make(chan struct{})
	reg.putHandlerFunc = func(w http.ResponseWriter, r *http.Request) bool {
		close(putSeen)
		_, _ = io.Copy(io.Discard, r.Body)
		close(bodyDone)
		w.WriteHeader(http.StatusBadRequest)
		return true
	}

	ct := []byte("layer-content")
	desc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    digest.FromBytes(ct),
		Size:      int64(len(ct)),
	}

	w, err := p.push(ctx, desc, remotes.MakeRefKey(ctx, desc), false)
	require.NoError(t, err)

	select {
	case <-putSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("PUT request never reached the registry")
	}

	require.NoError(t, w.Close())

	select {
	case <-bodyDone:
	case <-time.After(5 * time.Second):
		t.Fatal("upload request body was not closed by Close()")
	}
}

// A pipe handed over after Close() must be closed, not left in pipeC. With
// done closed and pipeC empty, both cases of the select in setPipe are ready
// and Go picks one at random, so the loop covers the done case and the
// re-check after the send.
func TestPushWriterSetPipeAfterClose(t *testing.T) {
	for range 100 {
		pw := newPushWriter(nil, "ref", digest.FromString("x"), NewInMemoryTracker(), false)
		require.NoError(t, pw.Close())

		pr, pwr := io.Pipe()
		defer pr.Close()
		pw.setPipe(pwr)

		readErr := make(chan error, 1)
		go func() {
			_, err := pr.Read(make([]byte, 1))
			readErr <- err
		}()
		select {
		case err := <-readErr:
			require.ErrorIs(t, err, io.ErrClosedPipe)
		case <-time.After(5 * time.Second):
			t.Fatal("pipe handed to setPipe after Close() was not closed")
		}
		require.Empty(t, pw.pipeC)
	}
}

func TestPushWriterConcurrentWriteClose(t *testing.T) {
	for range 200 {
		tracker := NewInMemoryTracker()
		tracker.SetStatus("ref", Status{Status: content.Status{Ref: "ref"}})
		pw := newPushWriter(nil, "ref", digest.FromString("x"), tracker, false)

		pr, pwr := io.Pipe()
		defer pr.Close()
		pw.setPipe(pwr)

		readErr := make(chan error, 1)
		go func() {
			_, err := io.Copy(io.Discard, pr)
			readErr <- err
		}()

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			pw.Write([]byte("x"))
		}()
		go func() {
			defer wg.Done()
			pw.Close()
		}()
		wg.Wait()

		select {
		case err := <-readErr:
			// Close() closes the pipe cleanly (nil from io.Copy); Write()
			// closes it with ErrClosedPipe when it loses the race.
			if err != nil {
				require.ErrorIs(t, err, io.ErrClosedPipe)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("upload pipe was left open after concurrent Write and Close")
		}
	}
}

func TestPushWriterReplacePipeAfterClose(t *testing.T) {
	pw := newPushWriter(nil, "ref", digest.FromString("x"), NewInMemoryTracker(), false)
	require.NoError(t, pw.Close())

	pr, pwr := io.Pipe()
	defer pr.Close()
	require.ErrorIs(t, pw.replacePipe(pwr), io.ErrClosedPipe)

	_, err := pr.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.ErrClosedPipe)
}

func TestPushWriterCloseWithQueuedRetryPipe(t *testing.T) {
	pw := newPushWriter(nil, "ref", digest.FromString("x"), NewInMemoryTracker(), false)

	// First pipe is already taken by Write.
	pr1, pwr1 := io.Pipe()
	defer pr1.Close()
	require.NoError(t, pw.replacePipe(pwr1))

	// A retry queues a replacement that Write never picks up.
	pr2, pwr2 := io.Pipe()
	defer pr2.Close()
	pw.setPipe(pwr2)

	require.NoError(t, pw.Close())

	readErr := make(chan error, 1)
	go func() {
		_, err := pr2.Read(make([]byte, 1))
		readErr <- err
	}()
	select {
	case err := <-readErr:
		require.ErrorIs(t, err, io.ErrClosedPipe)
	case <-time.After(5 * time.Second):
		t.Fatal("queued retry pipe was not closed by Close()")
	}
	require.Empty(t, pw.pipeC)
}

func TestPushWriterConcurrentSetPipeClose(t *testing.T) {
	for range 200 {
		pw := newPushWriter(nil, "ref", digest.FromString("x"), NewInMemoryTracker(), false)

		pr1, pwr1 := io.Pipe()
		defer pr1.Close()
		require.NoError(t, pw.replacePipe(pwr1))

		pr2, pwr2 := io.Pipe()
		defer pr2.Close()

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			pw.setPipe(pwr2)
		}()
		go func() {
			defer wg.Done()
			pw.Close()
		}()

		// p1 is already taken by Write, so p2 is never adopted and must
		// always end up closed with ErrClosedPipe.
		readErr := make(chan error, 1)
		go func() {
			_, err := pr2.Read(make([]byte, 1))
			readErr <- err
		}()
		select {
		case err := <-readErr:
			require.ErrorIs(t, err, io.ErrClosedPipe)
		case <-time.After(5 * time.Second):
			t.Fatal("pipe sent concurrently with Close() was left open")
		}
		wg.Wait()
	}
}

// setPipe, the first Write and Close all start together with nothing queued
// yet. Whatever the order, the pipe must end up closed: by Close (clean EOF)
// or at the handoff with io.ErrClosedPipe. A hang means a leaked request body.
func TestPushWriterConcurrentSetPipeWriteClose(t *testing.T) {
	for range 500 {
		tracker := NewInMemoryTracker()
		tracker.SetStatus("ref", Status{Status: content.Status{Ref: "ref"}})
		pw := newPushWriter(nil, "ref", digest.FromString("x"), tracker, false)

		pr, pwr := io.Pipe()
		defer pr.Close()

		readErr := make(chan error, 1)
		go func() {
			_, err := io.Copy(io.Discard, pr)
			readErr <- err
		}()

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			pw.setPipe(pwr)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, _ = pw.Write([]byte("x"))
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = pw.Close()
		}()
		close(start)
		wg.Wait()

		select {
		case err := <-readErr:
			if err != nil {
				require.ErrorIs(t, err, io.ErrClosedPipe)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("pipe was left open after concurrent setPipe, Write and Close")
		}
	}
}
