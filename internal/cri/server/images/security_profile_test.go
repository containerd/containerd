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

package images

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/containerd/callscreen"
	"github.com/containerd/containerd/v2/core/remotes"
	"github.com/containerd/containerd/v2/core/remotes/docker"
	"github.com/containerd/containerd/v2/internal/cri/instrument"
	profilestore "github.com/containerd/containerd/v2/internal/cri/store/securityprofile"
	"github.com/containerd/containerd/v2/pkg/imageverifier"
	"github.com/containerd/errdefs"
	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
	crierrors "k8s.io/cri-api/pkg/errors"
)

func profileRegistry(t *testing.T, data []byte, change func(*imagespec.Manifest)) (string, *atomic.Int32) {
	t.Helper()
	return profileRegistryWithLayerStatus(t, data, change, http.StatusOK)
}

func profileRegistryWithLayerStatus(t *testing.T, data []byte, change func(*imagespec.Manifest), layerStatus int) (string, *atomic.Int32) {
	t.Helper()
	layer := imagespec.Descriptor{MediaType: "application/octet-stream", Digest: digest.FromBytes(data), Size: int64(len(data))}
	manifest := imagespec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: imagespec.MediaTypeImageManifest, Config: imagespec.Descriptor{MediaType: seccompConfigMediaType, Digest: digest.FromString("{}"), Size: 2}, Layers: []imagespec.Descriptor{layer}}
	if change != nil {
		change(&manifest)
	}
	raw, err := json.Marshal(manifest)
	require.NoError(t, err)
	md := digest.FromBytes(raw)
	hits := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if user, password, ok := r.BasicAuth(); !ok || user != "test" || password != "secret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="profiles"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case strings.Contains(r.URL.Path, "/manifests/"):
			w.Header().Set("Content-Type", imagespec.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", md.String())
			w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
			if r.Method != "HEAD" {
				_, _ = w.Write(raw)
			}
		case strings.HasSuffix(r.URL.Path, digest.FromString("{}").String()):
			if manifest.Config.Data != nil {
				t.Error("unexpected request for embedded config")
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", "2")
			_, _ = w.Write([]byte("{}"))
		case strings.Contains(r.URL.Path, "/blobs/"):
			if layerStatus != http.StatusOK {
				w.WriteHeader(layerStatus)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			_, _ = w.Write(data)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://") + "/profiles@" + md.String(), hits
}

func profileService(t *testing.T) *GRPCCRIImageService {
	t.Helper()
	s, g := newTestCRIService()
	var err error
	s.securityProfiles, err = profilestore.NewStore(t.TempDir())
	require.NoError(t, err)
	return g
}

func TestSecurityProfilePullLifecycle(t *testing.T) {
	ctx := context.Background()
	ref, hits := profileRegistry(t, []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`), nil)
	g := profileService(t)
	req := &runtime.PullSecurityProfileRequest{Image: &runtime.ImageSpec{Image: ref}, Auth: &runtime.AuthConfig{Username: "test", Password: "secret"}, ProfileKind: runtime.SecurityProfileKind_Seccomp}
	response, err := g.PullSecurityProfile(ctx, req)
	require.NoError(t, err)
	require.False(t, response.Cached)
	before := hits.Load()
	req.Auth = nil // cached hits neither authenticate nor contact the registry
	response, err = g.PullSecurityProfile(ctx, req)
	require.NoError(t, err)
	require.True(t, response.Cached)
	require.Equal(t, before, hits.Load())
	alias := strings.Replace(ref, "/profiles@", "/alias@", 1)
	req.Image.Image = alias
	response, err = g.PullSecurityProfile(ctx, req)
	require.NoError(t, err)
	require.True(t, response.Cached)
	require.Equal(t, before, hits.Load())
	_, err = g.LoadSecurityProfile(alias)
	require.NoError(t, err)
	list, err := g.ListSecurityProfiles(ctx, &runtime.ListSecurityProfilesRequest{})
	require.NoError(t, err)
	require.Len(t, list.Profiles, 1)
	require.ElementsMatch(t, []string{ref, alias}, list.Profiles[0].Refs)
	images, err := g.ListImages(ctx, &runtime.ListImagesRequest{})
	require.NoError(t, err)
	require.Empty(t, images.Images)
	remove := &runtime.RemoveSecurityProfileRequest{Digest: list.Profiles[0].Digest}
	_, err = g.RemoveSecurityProfile(ctx, remove)
	require.NoError(t, err)
	_, err = g.RemoveSecurityProfile(ctx, remove)
	require.NoError(t, err)
	list, err = g.ListSecurityProfiles(ctx, &runtime.ListSecurityProfilesRequest{})
	require.NoError(t, err)
	require.Empty(t, list.Profiles)
}

func TestSecurityProfileConcurrentPullIsDeduplicated(t *testing.T) {
	ref, _ := profileRegistry(t, []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`), nil)
	g := profileService(t)
	request := &runtime.PullSecurityProfileRequest{
		Image:       &runtime.ImageSpec{Image: ref},
		Auth:        &runtime.AuthConfig{Username: "test", Password: "secret"},
		ProfileKind: runtime.SecurityProfileKind_Seccomp,
	}
	type result struct {
		cached bool
		err    error
	}
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			response, err := g.PullSecurityProfile(context.Background(), request)
			if response != nil {
				results <- result{cached: response.Cached, err: err}
				return
			}
			results <- result{err: err}
		}()
	}
	wg.Wait()
	close(results)
	cachedCount := 0
	for result := range results {
		require.NoError(t, result.err)
		if result.cached {
			cachedCount++
		}
	}
	require.Equal(t, 1, cachedCount)
}

func TestSecurityProfilePullRejects(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		change     func(*imagespec.Manifest)
	}{
		{name: "wrong kind", data: `{"defaultAction":"SCMP_ACT_ALLOW"}`, change: func(m *imagespec.Manifest) {
			m.Config.MediaType = "application/vnd.cncf.apparmor-profile.config.v1+json"
		}},
		{name: "no layers", data: `{}`, change: func(m *imagespec.Manifest) { m.Layers = nil }},
		{name: "two layers", data: `{}`, change: func(m *imagespec.Manifest) { m.Layers = append(m.Layers, m.Layers[0]) }},
		{name: "oversized descriptor", data: `{}`, change: func(m *imagespec.Manifest) { m.Layers[0].Size = profilestore.MaxSize + 1 }},
		{name: "layer longer than descriptor", data: `{"defaultAction":"SCMP_ACT_ALLOW"}`, change: func(m *imagespec.Manifest) { m.Layers[0].Size-- }},
		{name: "invalid JSON", data: `not JSON`},
		{name: "notify", data: `{"defaultAction":"SCMP_ACT_NOTIFY"}`},
		{name: "unknown member", data: `{"defaultAction":"SCMP_ACT_ALLOW","unknown":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, _ := profileRegistry(t, []byte(tc.data), tc.change)
			g := profileService(t)
			_, err := g.PullSecurityProfile(context.Background(), &runtime.PullSecurityProfileRequest{Image: &runtime.ImageSpec{Image: ref}, Auth: &runtime.AuthConfig{Username: "test", Password: "secret"}, ProfileKind: runtime.SecurityProfileKind_Seccomp})
			require.ErrorContains(t, err, crierrors.ErrSecurityProfileInvalid.Error())
			list, err := g.ListSecurityProfiles(context.Background(), &runtime.ListSecurityProfilesRequest{})
			require.NoError(t, err)
			require.Empty(t, list.Profiles)
		})
	}
	g := profileService(t)
	for _, kind := range []runtime.SecurityProfileKind{runtime.SecurityProfileKind_SecurityProfileKindUnspecified, runtime.SecurityProfileKind(2)} {
		_, err := g.PullSecurityProfile(context.Background(), &runtime.PullSecurityProfileRequest{ProfileKind: kind})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.True(t, strings.HasPrefix(status.Convert(err).Message(), crierrors.ErrSecurityProfileInvalid.Error()))
	}
}

func TestSecurityProfileResolutionError(t *testing.T) {
	d := digest.FromString("manifest")
	for _, tc := range []struct {
		name   string
		status int
		want   error
	}{
		{"oversized manifest", http.StatusOK, crierrors.ErrSecurityProfileInvalid},
		{"missing manifest", http.StatusNotFound, crierrors.ErrSecurityProfileInvalid},
		{"unavailable registry", http.StatusServiceUnavailable, crierrors.ErrRegistryUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status == http.StatusOK {
					w.Header().Set("Docker-Content-Digest", d.String())
					w.Header().Set("Content-Type", imagespec.MediaTypeImageManifest)
					w.Header().Set("Content-Length", strconv.FormatInt(docker.MaxManifestSize+1, 10))
				}
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(server.Close)
			ref := strings.TrimPrefix(server.URL, "http://") + "/profiles@" + d.String()
			_, err := profileService(t).PullSecurityProfile(t.Context(), &runtime.PullSecurityProfileRequest{
				Image: &runtime.ImageSpec{Image: ref}, ProfileKind: runtime.SecurityProfileKind_Seccomp,
			})
			require.ErrorIs(t, err, tc.want)
			require.True(t, strings.HasPrefix(err.Error(), tc.want.Error()))
		})
	}
}

func TestSecurityProfileLayerReadError(t *testing.T) {
	for _, tc := range []struct {
		code int
		want error
	}{
		{http.StatusNotFound, crierrors.ErrSecurityProfileInvalid},
		{http.StatusServiceUnavailable, crierrors.ErrRegistryUnavailable},
	} {
		t.Run(http.StatusText(tc.code), func(t *testing.T) {
			ref, _ := profileRegistryWithLayerStatus(t, []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`), nil, tc.code)
			g := profileService(t)
			_, err := g.PullSecurityProfile(t.Context(), &runtime.PullSecurityProfileRequest{
				Image: &runtime.ImageSpec{Image: ref}, ProfileKind: runtime.SecurityProfileKind_Seccomp,
				Auth: &runtime.AuthConfig{Username: "test", Password: "secret"},
			})
			require.ErrorIs(t, err, tc.want)
			require.True(t, strings.HasPrefix(err.Error(), tc.want.Error()))
		})
	}
}

type instrumentedProfileService struct {
	runtime.UnimplementedRuntimeServiceServer
	runtime.ImageServiceServer
}

func (instrumentedProfileService) IsInitialized() bool { return true }

type failingProfileVerifier struct{}

func (failingProfileVerifier) VerifyImage(context.Context, string, imagespec.Descriptor) (*imageverifier.Judgement, error) {
	return nil, &url.Error{Op: "Get", URL: "https://example.org/check?token=test-value", Err: io.ErrUnexpectedEOF}
}

func TestSecurityProfileUnknownRuntimeHandler(t *testing.T) {
	ref, hits := profileRegistry(t, []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`), nil)
	svc := instrument.NewService(instrumentedProfileService{ImageServiceServer: profileService(t)})
	_, err := svc.PullSecurityProfile(t.Context(), &runtime.PullSecurityProfileRequest{
		Image:       &runtime.ImageSpec{Image: ref, RuntimeHandler: "missing-handler"},
		ProfileKind: runtime.SecurityProfileKind_Seccomp,
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	msg := status.Convert(err).Message()
	require.True(t, strings.HasPrefix(msg, crierrors.ErrSecurityProfileInvalid.Error()), msg)
	require.Contains(t, msg, "missing-handler")
	require.Zero(t, hits.Load())
}

func TestSecurityProfileInstrumentedError(t *testing.T) {
	ref, _ := profileRegistry(t, []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`), nil)
	g := profileService(t)
	g.profileVerifiers = map[string]imageverifier.ImageVerifier{"policy": failingProfileVerifier{}}
	svc := instrument.NewService(instrumentedProfileService{ImageServiceServer: g})
	_, err := svc.PullSecurityProfile(t.Context(), &runtime.PullSecurityProfileRequest{
		Image: &runtime.ImageSpec{Image: ref}, ProfileKind: runtime.SecurityProfileKind_Seccomp,
		Auth: &runtime.AuthConfig{Username: "test", Password: "secret"},
	})
	require.Error(t, err)
	msg := status.Convert(err).Message()
	require.True(t, strings.HasPrefix(msg, crierrors.ErrSignatureValidationFailed.Error()))
	require.Contains(t, msg, "REDACTED")
	require.NotContains(t, msg, "test-value")
}

type acceptingProfileVerifier struct{ offline bool }

func (v acceptingProfileVerifier) VerifyImage(context.Context, string, imagespec.Descriptor) (*imageverifier.Judgement, error) {
	return &imageverifier.Judgement{OK: true, Offline: v.offline}, nil
}

func TestSecurityProfileCachedVerification(t *testing.T) {
	ref, hits := profileRegistry(t, []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`), nil)
	g := profileService(t)
	req := &runtime.PullSecurityProfileRequest{
		Image: &runtime.ImageSpec{Image: ref}, ProfileKind: runtime.SecurityProfileKind_Seccomp,
		Auth: &runtime.AuthConfig{Username: "test", Password: "secret"},
	}
	_, err := g.PullSecurityProfile(t.Context(), req)
	require.NoError(t, err)
	before := hits.Load()
	g.profileVerifiers = map[string]imageverifier.ImageVerifier{"local": acceptingProfileVerifier{offline: true}}
	for _, offline := range []bool{false, true} {
		g.profileVerifiers["second"] = acceptingProfileVerifier{offline: offline}
		response, err := g.PullSecurityProfile(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, offline, response.Cached)
		require.Equal(t, before, hits.Load())
	}
}

type revisionedVerifier struct {
	revision string
	calls    int
	reject   bool
}

func (v *revisionedVerifier) SecurityProfilePolicyRevision() string { return v.revision }

func (v *revisionedVerifier) VerifyImage(context.Context, string, imagespec.Descriptor) (*imageverifier.Judgement, error) {
	v.calls++
	return &imageverifier.Judgement{OK: !v.reject}, nil
}

func TestSecurityProfilePolicyRevision(t *testing.T) {
	ref, hits := profileRegistry(t, []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`), nil)
	root := t.TempDir()
	first := &revisionedVerifier{revision: "v1"}
	second := &revisionedVerifier{revision: "v1"}
	open := func() *GRPCCRIImageService {
		g := profileService(t)
		store, err := profilestore.NewStore(root)
		require.NoError(t, err)
		g.securityProfiles = store
		g.profileVerifiers = map[string]imageverifier.ImageVerifier{"first": first, "second": second}
		return g
	}
	g := open()
	req := &runtime.PullSecurityProfileRequest{
		Image: &runtime.ImageSpec{Image: ref}, ProfileKind: runtime.SecurityProfileKind_Seccomp,
		Auth: &runtime.AuthConfig{Username: "test", Password: "secret"},
	}
	pull := func(cached bool) {
		t.Helper()
		resp, err := g.PullSecurityProfile(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, cached, resp.Cached)
	}
	pull(false)
	before := hits.Load()
	g = open()
	req.Auth = nil
	pull(true)
	require.Equal(t, 1, first.calls)
	require.Equal(t, 1, second.calls)

	second.revision, second.reject = "v2", true
	_, err := g.PullSecurityProfile(t.Context(), req)
	require.ErrorIs(t, err, crierrors.ErrSignatureValidationFailed)
	second.reject = false
	pull(false)
	pull(true)
	require.Equal(t, 1, first.calls)
	require.Equal(t, 3, second.calls)

	req.Image.Image = strings.Replace(ref, "/profiles@", "/alias@", 1)
	pull(false)
	g = open()
	pull(true)
	require.Equal(t, 2, first.calls)
	require.Equal(t, 4, second.calls)
	second.revision = ""
	pull(false)
	pull(false)
	require.Equal(t, 2, first.calls)
	require.Equal(t, 6, second.calls)
	require.Equal(t, before, hits.Load())
}

type rejectingProfileVerifier struct{}

func (rejectingProfileVerifier) VerifyImage(context.Context, string, imagespec.Descriptor) (*imageverifier.Judgement, error) {
	return &imageverifier.Judgement{OK: false, Reason: "signature rejected (exit code 1)\nhttps://example.org/check?token=test-value"}, nil
}

func TestSecurityProfileSignatureRejected(t *testing.T) {
	ref, _ := profileRegistry(t, []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`), nil)
	g := profileService(t)
	g.profileVerifiers = map[string]imageverifier.ImageVerifier{"policy": rejectingProfileVerifier{}}
	_, err := g.PullSecurityProfile(context.Background(), &runtime.PullSecurityProfileRequest{Image: &runtime.ImageSpec{Image: ref}, Auth: &runtime.AuthConfig{Username: "test", Password: "secret"}, ProfileKind: runtime.SecurityProfileKind_Seccomp})
	require.ErrorContains(t, err, crierrors.ErrSignatureValidationFailed.Error())
	require.ErrorContains(t, err, "signature rejected (exit code 1)")
	require.NotContains(t, err.Error(), "test-value")
	require.NotContains(t, err.Error(), "\n")
}

type countingRejectingProfileVerifier struct {
	calls atomic.Int32
}

func (v *countingRejectingProfileVerifier) VerifyImage(context.Context, string, imagespec.Descriptor) (*imageverifier.Judgement, error) {
	v.calls.Add(1)
	return &imageverifier.Judgement{OK: false}, nil
}

func TestSecurityProfilePolicyAfterRestart(t *testing.T) {
	ref, hits := profileRegistry(t, []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`), nil)
	root := t.TempDir()
	g := profileService(t)
	var err error
	g.securityProfiles, err = profilestore.NewStore(root)
	require.NoError(t, err)
	req := &runtime.PullSecurityProfileRequest{
		Image: &runtime.ImageSpec{Image: ref}, ProfileKind: runtime.SecurityProfileKind_Seccomp,
		Auth: &runtime.AuthConfig{Username: "test", Password: "secret"},
	}
	_, err = g.PullSecurityProfile(t.Context(), req)
	require.NoError(t, err)
	before := hits.Load()
	g = profileService(t)
	g.securityProfiles, err = profilestore.NewStore(root)
	require.NoError(t, err)
	g.profileVerifiers = map[string]imageverifier.ImageVerifier{"new": rejectingProfileVerifier{}}
	_, err = g.PullSecurityProfile(t.Context(), req)
	require.ErrorIs(t, err, crierrors.ErrSignatureValidationFailed)
	require.Equal(t, before, hits.Load())
}

func TestSecurityProfileCacheIOFailure(t *testing.T) {
	root := t.TempDir()
	g := profileService(t)
	var err error
	g.securityProfiles, err = profilestore.NewStore(root)
	require.NoError(t, err)
	ref, hits := profileRegistry(t, []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`), nil)
	require.NoError(t, os.Remove(root))
	require.NoError(t, os.WriteFile(root, nil, 0600))
	_, err = g.PullSecurityProfile(t.Context(), &runtime.PullSecurityProfileRequest{
		Image: &runtime.ImageSpec{Image: ref}, ProfileKind: runtime.SecurityProfileKind_Seccomp,
	})
	var pathErr *os.PathError
	require.ErrorAs(t, err, &pathErr)
	require.NotErrorIs(t, err, crierrors.ErrSecurityProfileInvalid)
	require.Zero(t, hits.Load())
}

func TestSecurityProfileCachedDigestAliasMustBeVerified(t *testing.T) {
	ref, _ := profileRegistry(t, []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`), nil)
	g := profileService(t)
	request := &runtime.PullSecurityProfileRequest{
		Image:       &runtime.ImageSpec{Image: ref},
		Auth:        &runtime.AuthConfig{Username: "test", Password: "secret"},
		ProfileKind: runtime.SecurityProfileKind_Seccomp,
	}
	_, err := g.PullSecurityProfile(context.Background(), request)
	require.NoError(t, err)

	verifier := &countingRejectingProfileVerifier{}
	g.profileVerifiers = map[string]imageverifier.ImageVerifier{"reject": verifier}
	parts := strings.SplitN(ref, "@", 2)
	alias := strings.TrimSuffix(parts[0], "/profiles") + "/other@" + parts[1]
	request.Image = &runtime.ImageSpec{Image: alias}
	_, err = g.PullSecurityProfile(context.Background(), request)
	require.ErrorContains(t, err, crierrors.ErrSignatureValidationFailed.Error())
	require.EqualValues(t, 1, verifier.calls.Load())
	_, err = g.LoadSecurityProfile(alias)
	require.True(t, errdefs.IsNotFound(err))
}

func TestSecurityProfilePullProgressTimeoutAndLimiterRelease(t *testing.T) {
	data := []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`)
	layer := imagespec.Descriptor{MediaType: "application/octet-stream", Digest: digest.FromBytes(data), Size: int64(len(data))}
	manifest := imagespec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: imagespec.MediaTypeImageManifest,
		Config:    imagespec.Descriptor{MediaType: seccompConfigMediaType, Digest: digest.FromString("{}"), Size: 2},
		Layers:    []imagespec.Descriptor{layer},
	}
	manifestData, err := json.Marshal(manifest)
	require.NoError(t, err)
	manifestDigest := digest.FromBytes(manifestData)
	stalled := make(chan struct{})
	var stalledOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, password, ok := r.BasicAuth(); !ok || user != "test" || password != "secret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="profiles"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case strings.Contains(r.URL.Path, "/manifests/"):
			w.Header().Set("Content-Type", imagespec.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", manifestDigest.String())
			w.Header().Set("Content-Length", strconv.Itoa(len(manifestData)))
			if r.Method != http.MethodHead {
				_, _ = w.Write(manifestData)
			}
		case strings.HasSuffix(r.URL.Path, digest.FromString("{}").String()):
			w.Header().Set("Content-Length", "2")
			_, _ = w.Write([]byte("{}"))
		case strings.Contains(r.URL.Path, "/blobs/"):
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			stalledOnce.Do(func() { close(stalled) })
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	g := profileService(t)
	g.config.ImagePullProgressTimeout = "50ms"
	g.downloadLimiter = semaphore.NewWeighted(1)
	ref := strings.TrimPrefix(server.URL, "http://") + "/profile@" + manifestDigest.String()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	_, err = g.PullSecurityProfile(ctx, &runtime.PullSecurityProfileRequest{
		Image:       &runtime.ImageSpec{Image: ref},
		Auth:        &runtime.AuthConfig{Username: "test", Password: "secret"},
		ProfileKind: runtime.SecurityProfileKind_Seccomp,
	})
	require.Error(t, err)
	require.Less(t, time.Since(started), time.Second)
	select {
	case <-stalled:
	case <-time.After(time.Second):
		t.Fatal("registry request was not canceled after the progress timeout")
	}
	limiterCtx, limiterCancel := context.WithTimeout(context.Background(), time.Second)
	defer limiterCancel()
	require.NoError(t, g.downloadLimiter.Acquire(limiterCtx, 1))
	g.downloadLimiter.Release(1)
}

func TestSecurityProfileBlobIntegrity(t *testing.T) {
	data := []byte("{}")
	fetcher := remotes.FetcherFunc(func(context.Context, imagespec.Descriptor) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	})
	for _, desc := range []imagespec.Descriptor{
		{Digest: digest.FromString("different"), Size: int64(len(data))},
		{Digest: digest.FromBytes(data), Size: 1},
		{Digest: digest.FromBytes(data), Size: profilestore.MaxSize + 1},
	} {
		_, err := fetchProfileBlob(context.Background(), fetcher, desc, profilestore.MaxSize)
		require.ErrorContains(t, err, crierrors.ErrSecurityProfileInvalid.Error())
	}
}

func TestSecurityProfileBlobErrors(t *testing.T) {
	desc := imagespec.Descriptor{Digest: digest.FromString("{}"), Size: 2}
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"missing", errdefs.ErrNotFound, crierrors.ErrSecurityProfileInvalid},
		{"precondition", errdefs.ErrFailedPrecondition, crierrors.ErrSecurityProfileInvalid},
		{"policy", fmt.Errorf("%w: %w", errdefs.ErrFailedPrecondition, callscreen.ErrDenied), crierrors.ErrRegistryUnavailable},
		{"transient", io.ErrUnexpectedEOF, crierrors.ErrRegistryUnavailable},
	} {
		for _, stage := range []string{"fetch", "read"} {
			t.Run(tc.name+"/"+stage, func(t *testing.T) {
				fetcher := remotes.FetcherFunc(func(context.Context, imagespec.Descriptor) (io.ReadCloser, error) {
					if stage == "fetch" {
						return nil, tc.err
					}
					return io.NopCloser(iotest.ErrReader(tc.err)), nil
				})
				_, err := fetchProfileBlob(t.Context(), fetcher, desc, profilestore.MaxSize)
				require.ErrorIs(t, err, tc.want)
				if tc.want == crierrors.ErrRegistryUnavailable {
					require.NotErrorIs(t, err, crierrors.ErrSecurityProfileInvalid)
				}
			})
		}
	}
}

type profileBlobReader struct {
	*bytes.Reader
	closed bool
}

func (r *profileBlobReader) Close() error {
	r.closed = true
	return nil
}

func TestSecurityProfileBlobReadLimit(t *testing.T) {
	const limit = 16
	data := make([]byte, 2*limit)
	r := &profileBlobReader{Reader: bytes.NewReader(data)}
	fetcher := remotes.FetcherFunc(func(context.Context, imagespec.Descriptor) (io.ReadCloser, error) {
		return r, nil
	})
	desc := imagespec.Descriptor{Digest: digest.FromBytes(data[:limit]), Size: limit}
	_, err := fetchProfileBlob(t.Context(), fetcher, desc, limit)
	require.ErrorIs(t, err, crierrors.ErrSecurityProfileInvalid)
	require.LessOrEqual(t, len(data)-r.Len(), limit+1)
	require.True(t, r.closed)
}

func TestSecurityProfileEmbeddedData(t *testing.T) {
	data := []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`)
	ref, _ := profileRegistryWithLayerStatus(t, data, func(m *imagespec.Manifest) {
		m.ArtifactType = seccompConfigMediaType
		m.Config.MediaType = imagespec.MediaTypeEmptyJSON
		m.Config.Data = []byte("{}")
		m.Layers[0].Data = data
	}, http.StatusNotFound)
	g := profileService(t)
	_, err := g.PullSecurityProfile(t.Context(), &runtime.PullSecurityProfileRequest{
		Image: &runtime.ImageSpec{Image: ref}, ProfileKind: runtime.SecurityProfileKind_Seccomp,
		Auth: &runtime.AuthConfig{Username: "test", Password: "secret"},
	})
	require.NoError(t, err)

	fetcher := remotes.FetcherFunc(func(context.Context, imagespec.Descriptor) (io.ReadCloser, error) {
		t.Fatal("embedded data must not trigger a blob request")
		return nil, nil
	})
	for _, desc := range []imagespec.Descriptor{
		{Data: data, Digest: digest.FromBytes(data), Size: 1},
		{Data: data, Digest: digest.FromString("wrong"), Size: int64(len(data))},
	} {
		_, err := fetchProfileBlob(t.Context(), fetcher, desc, profilestore.MaxSize)
		require.ErrorIs(t, err, crierrors.ErrSecurityProfileInvalid)
	}
}

func TestSecurityProfileEmptyConfig(t *testing.T) {
	ref, _ := profileRegistry(t, []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`), func(m *imagespec.Manifest) {
		m.ArtifactType = seccompConfigMediaType
		m.Config.MediaType = imagespec.MediaTypeEmptyJSON
	})
	g := profileService(t)
	_, err := g.PullSecurityProfile(context.Background(), &runtime.PullSecurityProfileRequest{Image: &runtime.ImageSpec{Image: ref}, Auth: &runtime.AuthConfig{Username: "test", Password: "secret"}, ProfileKind: runtime.SecurityProfileKind_Seccomp})
	require.NoError(t, err)
}

func TestSecurityProfileIgnoresDescriptorURLs(t *testing.T) {
	var externalRequests atomic.Int32
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		externalRequests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(external.Close)
	ref, _ := profileRegistry(t, []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`), func(manifest *imagespec.Manifest) {
		manifest.Config.URLs = []string{external.URL + "/config"}
		manifest.Layers[0].URLs = []string{external.URL + "/layer"}
	})
	g := profileService(t)
	_, err := g.PullSecurityProfile(context.Background(), &runtime.PullSecurityProfileRequest{
		Image:       &runtime.ImageSpec{Image: ref},
		Auth:        &runtime.AuthConfig{Username: "test", Password: "secret"},
		ProfileKind: runtime.SecurityProfileKind_Seccomp,
	})
	require.NoError(t, err)
	require.Zero(t, externalRequests.Load())
}

func TestSecurityProfileMetricsUseStoredUsage(t *testing.T) {
	root := filepath.Join(t.TempDir(), "profiles")
	store, err := profilestore.NewStore(root)
	require.NoError(t, err)
	data := []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`)
	require.NoError(t, store.Put("registry.example/profile@"+digest.FromString("manifest").String(), data, 123, nil))
	previous := securityProfileMetricsStore.Swap(store)
	t.Cleanup(func() { securityProfileMetricsStore.Store(previous) })
	// Scrapes must use the snapshot even if the on-disk directory is unavailable.
	require.NoError(t, os.Rename(root, root+".moved"))
	require.Equal(t, float64(1), securityProfileUsage(false))
	require.Equal(t, float64(len(data)), securityProfileUsage(true))
}
