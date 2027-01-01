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

// Package securityprofile stores validated OCI seccomp artifacts independently of images.
package securityprofile

import (
	// Register the hash implementations used by go-digest for profile references.
	_ "crypto/sha256"
	_ "crypto/sha512"
	"errors"
	"fmt"

	"github.com/distribution/reference"
	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	merger "sigs.k8s.io/security-profiles-merger/seccomp"
)

// MaxSize bounds an untrusted seccomp document before decoding it.
const (
	MaxSize = 1 << 20
)

// ReferenceDigest requires a named, digest-pinned reference. Tags alone are mutable.
func ReferenceDigest(ref string) (digest.Digest, error) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", err
	}
	canonical, ok := named.(reference.Canonical)
	if !ok {
		return "", errors.New("security profile reference must be digest-pinned")
	}
	d := canonical.Digest()
	if err := d.Validate(); err != nil {
		return "", err
	}
	return d, nil
}

// Decode validates the untrusted document on both pull and use, including cached pulls.
func Decode(data []byte) (*specs.LinuxSeccomp, error) {
	if len(data) > MaxSize {
		return nil, fmt.Errorf("security profile exceeds %d bytes", MaxSize)
	}
	var profile specs.LinuxSeccomp
	if err := merger.UnmarshalStrict(data, &profile); err != nil {
		return nil, err
	}
	if err := merger.ValidateArtifact(&profile); err != nil {
		return nil, err
	}
	return &profile, nil
}
