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

package v1manifest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSaveKeyInfoKeepsPrivateKeysPrivate(t *testing.T) {
	priv, err := GenKeyInfo()
	require.NoError(t, err)

	privDir := filepath.Join(t.TempDir(), "private")
	privPath, err := SaveKeyInfo(priv, "private", privDir)
	require.NoError(t, err)
	info, err := os.Stat(privDir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	info, err = os.Stat(privPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// Saving again over a file with a wider mode narrows it.
	require.NoError(t, os.Chmod(privPath, 0o644))
	_, err = SaveKeyInfo(priv, "private", privDir)
	require.NoError(t, err)
	info, err = os.Stat(privPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}
