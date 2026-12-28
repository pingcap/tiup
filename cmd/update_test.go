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
// See the License for the specific language governing permissions and
// limitations under the License.

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/pingcap/tiup/pkg/environment"
	"github.com/pingcap/tiup/pkg/localdata"
	"github.com/stretchr/testify/require"
)

func newTestEnv(t *testing.T) (*environment.Environment, string) {
	t.Helper()
	// Resolve symlinks so the temp dir itself (e.g. /tmp on macOS) is not a factor.
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	env := &environment.Environment{}
	env.SetProfile(localdata.NewProfile(home, &localdata.TiUPConfig{}))
	return env, home
}

func writeExe(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o755))
}

func TestCheckTiUPBinaryPath(t *testing.T) {
	t.Run("regular binary", func(t *testing.T) {
		env, home := newTestEnv(t)
		bin := filepath.Join(home, "bin", "tiup")
		writeExe(t, bin)
		require.NoError(t, checkTiUPBinaryPath(env, bin))
	})

	t.Run("managed symlink", func(t *testing.T) {
		env, home := newTestEnv(t)
		comp := filepath.Join(home, "components", "tiup", "v1.0.0", "tiup")
		writeExe(t, comp)
		require.NoError(t, os.MkdirAll(filepath.Join(home, "bin"), 0o755))
		require.NoError(t, os.Symlink(comp, filepath.Join(home, "bin", "tiup")))
		// Linux reports the resolved path from os.Executable.
		require.NoError(t, checkTiUPBinaryPath(env, comp))
		require.NoError(t, checkTiUPBinaryPath(env, filepath.Join(home, "bin", "tiup")))
	})

	t.Run("external executable", func(t *testing.T) {
		env, home := newTestEnv(t)
		writeExe(t, filepath.Join(home, "bin", "tiup"))
		ext := filepath.Join(t.TempDir(), "tiup")
		writeExe(t, ext)
		require.Error(t, checkTiUPBinaryPath(env, ext))
	})

	t.Run("symlink to outside TIUP_HOME", func(t *testing.T) {
		env, home := newTestEnv(t)
		ext := filepath.Join(t.TempDir(), "tiup")
		writeExe(t, ext)
		require.NoError(t, os.MkdirAll(filepath.Join(home, "bin"), 0o755))
		require.NoError(t, os.Symlink(ext, filepath.Join(home, "bin", "tiup")))
		require.Error(t, checkTiUPBinaryPath(env, ext))
	})

	t.Run("relative TIUP_HOME", func(t *testing.T) {
		_, home := newTestEnv(t)
		bin := filepath.Join(home, "bin", "tiup")
		writeExe(t, bin)
		wd, err := os.Getwd()
		require.NoError(t, err)
		rel, err := filepath.Rel(wd, home)
		require.NoError(t, err)
		env := &environment.Environment{}
		env.SetProfile(localdata.NewProfile(rel, &localdata.TiUPConfig{}))
		require.NoError(t, checkTiUPBinaryPath(env, bin))
	})

	t.Run("missing", func(t *testing.T) {
		env, home := newTestEnv(t)
		require.Error(t, checkTiUPBinaryPath(env, filepath.Join(home, "bin", "tiup")))
	})
}

func TestRemoveLinkBackup(t *testing.T) {
	env, home := newTestEnv(t)
	require.NoError(t, removeLinkBackup(env)) // nothing to remove

	backup := filepath.Join(home, "bin", "tiup.old")
	writeExe(t, backup)
	require.NoError(t, removeLinkBackup(env))
	require.NoFileExists(t, backup)
}
