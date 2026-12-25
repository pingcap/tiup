// Copyright 2026 PingCAP, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package model

import (
	"testing"
	"time"

	"github.com/pingcap/errors"
	"github.com/pingcap/tiup/pkg/repository/v1manifest"
	"github.com/stretchr/testify/require"
)

func genKeys(t *testing.T, n int) []*v1manifest.KeyInfo {
	keys := make([]*v1manifest.KeyInfo, 0, n)
	for range n {
		k, err := v1manifest.GenKeyInfo()
		require.NoError(t, err)
		keys = append(keys, k)
	}
	return keys
}

// newTestRoot builds a root manifest of the given version whose root role
// holds rootKeys and whose other roles hold one fresh key each.
func newTestRoot(t *testing.T, version uint, rootKeys []*v1manifest.KeyInfo) *v1manifest.Root {
	root := v1manifest.NewRoot(time.Now())
	root.Version = version
	require.NoError(t, root.SetRole(root, rootKeys...))
	others := genKeys(t, 1)
	require.NoError(t, root.SetRole(v1manifest.NewIndex(time.Now()), others...))
	require.NoError(t, root.SetRole(v1manifest.NewSnapshot(time.Now()), others...))
	require.NoError(t, root.SetRole(v1manifest.NewTimestamp(time.Now()), others...))
	return root
}

func signRoot(t *testing.T, root *v1manifest.Root, keys ...*v1manifest.KeyInfo) *v1manifest.Manifest {
	m, err := v1manifest.SignManifest(root, keys...)
	require.NoError(t, err)
	return m
}

func keyID(t *testing.T, k *v1manifest.KeyInfo) string {
	id, err := k.ID()
	require.NoError(t, err)
	return id
}

func TestVerifyRootManifestAcceptsSignaturesFromTrustedKeys(t *testing.T) {
	trustedKeys := genKeys(t, 3)
	old := signRoot(t, newTestRoot(t, 1, trustedKeys), trustedKeys...)

	// Same keys, next version.
	same := signRoot(t, newTestRoot(t, 2, trustedKeys), trustedKeys...)
	require.NoError(t, verifyRootManifest(old, same))

	// Rotation to new keys, signed by both the trusted and the new keys.
	newKeys := genKeys(t, 3)
	rotated := signRoot(t, newTestRoot(t, 2, newKeys), append(append([]*v1manifest.KeyInfo{}, trustedKeys...), newKeys...)...)
	require.NoError(t, verifyRootManifest(old, rotated))
}

// A submitted root that lists attacker keys under the trusted key IDs and is
// signed by those attacker keys must be rejected: signatures are checked
// against the trusted keys, not against the keys in the submitted root.
func TestVerifyRootManifestRejectsAttackerKeysUnderTrustedIDs(t *testing.T) {
	trustedKeys := genKeys(t, 3)
	old := signRoot(t, newTestRoot(t, 1, trustedKeys), trustedKeys...)

	attackerKeys := genKeys(t, 3)
	forged := newTestRoot(t, 2, attackerKeys)
	role := forged.Roles[v1manifest.ManifestTypeRoot]
	role.Keys = map[string]*v1manifest.KeyInfo{}
	for i, k := range attackerKeys {
		pub, err := k.Public()
		require.NoError(t, err)
		role.Keys[keyID(t, trustedKeys[i])] = pub
	}
	m := signRoot(t, forged, attackerKeys...)
	for i := range m.Signatures {
		m.Signatures[i].KeyID = keyID(t, trustedKeys[i])
	}

	err := verifyRootManifest(old, m)
	require.Error(t, err)
	require.True(t, errors.Cause(err) == ErrorWrongSignature, "%v", err)
}

func TestVerifyRootManifestRejectsTooFewTrustedSignatures(t *testing.T) {
	trustedKeys := genKeys(t, 3)
	old := signRoot(t, newTestRoot(t, 1, trustedKeys), trustedKeys...)

	// Signed only by new keys, and by too few trusted keys.
	newKeys := genKeys(t, 3)
	onlyNew := signRoot(t, newTestRoot(t, 2, newKeys), newKeys...)
	require.Error(t, verifyRootManifest(old, onlyNew))
	partial := signRoot(t, newTestRoot(t, 2, newKeys), append([]*v1manifest.KeyInfo{trustedKeys[0]}, newKeys...)...)
	require.Error(t, verifyRootManifest(old, partial))

	// Signed by enough trusted keys, but not by the new root's own keys.
	onlyTrusted := signRoot(t, newTestRoot(t, 2, newKeys), trustedKeys...)
	require.Error(t, verifyRootManifest(old, onlyTrusted))

	// A signature whose key ID appears in neither root is ignored, not dereferenced.
	unknown := signRoot(t, newTestRoot(t, 2, trustedKeys), trustedKeys[:2]...)
	unknown.Signatures = append(unknown.Signatures, v1manifest.Signature{KeyID: "not-a-key", Sig: "AA=="})
	require.Error(t, verifyRootManifest(old, unknown))
}

func TestVerifyRootManifestRejectsKeyWhoseIDDoesNotMatch(t *testing.T) {
	trustedKeys := genKeys(t, 3)
	old := signRoot(t, newTestRoot(t, 1, trustedKeys), trustedKeys...)

	// The trusted keys sign, but the new root files a key under the wrong ID.
	bad := newTestRoot(t, 2, trustedKeys)
	role := bad.Roles[v1manifest.ManifestTypeRoot]
	extra := genKeys(t, 1)[0]
	pub, err := extra.Public()
	require.NoError(t, err)
	role.Keys[keyID(t, genKeys(t, 1)[0])] = pub
	require.Error(t, verifyRootManifest(old, signRoot(t, bad, trustedKeys...)))
}

// The bytes that are verified are the bytes that were signed, also for characters that encoding/json escapes.
func TestVerifyRootManifestKeepsSignedBytes(t *testing.T) {
	trustedKeys := genKeys(t, 3)
	old := signRoot(t, newTestRoot(t, 1, trustedKeys), trustedKeys...)
	root := newTestRoot(t, 2, trustedKeys)
	root.Roles[v1manifest.ManifestTypeIndex].URL = "/index.json?a=1&b=<2>"
	require.NoError(t, verifyRootManifest(old, signRoot(t, root, trustedKeys...)))
}

func TestVerifyRootManifestRejectsNullEntries(t *testing.T) {
	trustedKeys := genKeys(t, 3)
	old := signRoot(t, newTestRoot(t, 1, trustedKeys), trustedKeys...)
	for name, damage := range map[string]func(*v1manifest.Root){
		"no root role": func(r *v1manifest.Root) { delete(r.Roles, v1manifest.ManifestTypeRoot) },
		"null role":    func(r *v1manifest.Root) { r.Roles[v1manifest.ManifestTypeIndex] = nil },
		"null key":     func(r *v1manifest.Root) { r.Roles[v1manifest.ManifestTypeRoot].Keys["null"] = nil },
	} {
		t.Run(name, func(t *testing.T) {
			root := newTestRoot(t, 2, trustedKeys)
			damage(root)
			require.Error(t, verifyRootManifest(old, signRoot(t, root, trustedKeys...)))
		})
	}
}

func TestVerifyRootManifestRequiresNextVersion(t *testing.T) {
	trustedKeys := genKeys(t, 3)
	old := signRoot(t, newTestRoot(t, 1, trustedKeys), trustedKeys...)
	skipped := signRoot(t, newTestRoot(t, 3, trustedKeys), trustedKeys...)
	err := verifyRootManifest(old, skipped)
	require.True(t, errors.Cause(err) == ErrorWrongManifestVersion, "%v", err)
}
