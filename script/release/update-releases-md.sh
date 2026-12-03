#!/usr/bin/env bash

#   Copyright The containerd Authors.

#   Licensed under the Apache License, Version 2.0 (the "License");
#   you may not use this file except in compliance with the License.
#   You may obtain a copy of the License at

#       http://www.apache.org/licenses/LICENSE-2.0

#   Unless required by applicable law or agreed to in writing, software
#   distributed under the License is distributed on an "AS IS" BASIS,
#   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
#   See the License for the specific language governing permissions and
#   limitations under the License.

#
# Updates the "Current State of containerd Releases" table in RELEASES.md
# so that each release branch links to its latest patch release tag.
#
# Usage: update-releases-md.sh [RELEASES.md]
#
# Environment variables:
#   REPO_URL: the repository to read the tags from
#             (default: https://github.com/containerd/containerd.git)
#
set -eu -o pipefail

RELEASES_MD="${1:-RELEASES.md}"
REPO_URL="${REPO_URL:-https://github.com/containerd/containerd.git}"
TAG_URL_PREFIX="https://github.com/containerd/containerd/releases/tag/"

tags="$(git ls-remote --tags --refs "${REPO_URL}" 'refs/tags/v*' | sed -e 's,^.*refs/tags/,,')"

# Release branches whose row links to a release tag, e.g., "2.3"
minors="$(grep -oE "^\| \[[0-9]+\.[0-9]+\]\(${TAG_URL_PREFIX//./\\.}v[0-9]+\.[0-9]+\.[0-9]+\)" "${RELEASES_MD}" |
	sed -E 's,^\| \[([0-9.]+)\].*,\1,')"

for minor in ${minors}; do
	# Only stable patch releases (no -rc, -beta, etc.)
	latest="$(grep -E "^v${minor//./\\.}\.[0-9]+$" <<<"${tags}" | sort -V | tail -n 1 || true)"
	if [ -z "${latest}" ]; then
		echo >&2 "WARNING: no tag found for ${minor}, skipping"
		continue
	fi
	echo >&2 "${minor}: ${latest}"
	# Replace the tag in the link, keeping the table column width when possible.
	MINOR="${minor}" LATEST="${latest}" PREFIX="${TAG_URL_PREFIX}" perl -pi -e '
		s{^\| (\[\Q$ENV{MINOR}\E\]\(\Q$ENV{PREFIX}\Ev\Q$ENV{MINOR}\E\.\d+\))( *)\|}{
			my $old = $1 . $2;
			my $new = "[$ENV{MINOR}]($ENV{PREFIX}$ENV{LATEST})";
			my $pad = length($old) - length($new);
			$pad = 1 if $pad < 1;
			"| " . $new . (" " x $pad) . "|";
		}e;
	' "${RELEASES_MD}"
done
