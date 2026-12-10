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

package environment

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o755))
}

func yes(string, bool) error { return nil }

func TestLinkTiUPKeepsBackup(t *testing.T) {
	home := t.TempDir()
	target := filepath.Join(home, "bin", "tiup")
	v1 := filepath.Join(home, "components", "tiup", "v1", "tiup")
	v2 := filepath.Join(home, "components", "tiup", "v2", "tiup")
	writeFile(t, target, "orig")
	writeFile(t, v1, "v1")
	writeFile(t, v2, "v2")

	require.NoError(t, linkBinary("tiup", v1, target))
	got, err := os.Readlink(target)
	require.NoError(t, err)
	require.Equal(t, v1, got)
	b, err := os.ReadFile(target + ".old")
	require.NoError(t, err)
	require.Equal(t, "orig", string(b))

	// Relinking must not clobber the original backup with the symlink.
	require.NoError(t, linkBinary("tiup", v2, target))
	got, err = os.Readlink(target)
	require.NoError(t, err)
	require.Equal(t, v2, got)
	b, err = os.ReadFile(target + ".old")
	require.NoError(t, err)
	require.Equal(t, "orig", string(b))
	require.NoFileExists(t, target+".replaced")
}

func TestLinkOtherComponentCleansBackup(t *testing.T) {
	home := t.TempDir()
	target := filepath.Join(home, "bin", "foo")
	src := filepath.Join(home, "components", "foo", "v1", "foo")
	writeFile(t, target, "orig")
	writeFile(t, src, "v1")

	require.NoError(t, linkBinary("foo", src, target))
	got, err := os.Readlink(target)
	require.NoError(t, err)
	require.Equal(t, src, got)
	require.NoFileExists(t, target+".old")
	require.NoFileExists(t, target+".replaced")
}

func TestLinkOverBrokenSymlink(t *testing.T) {
	home := t.TempDir()
	target := filepath.Join(home, "bin", "foo")
	src := filepath.Join(home, "components", "foo", "v1", "foo")
	writeFile(t, src, "v1")
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(home, "missing"), target))

	require.NoError(t, linkBinary("foo", src, target))
	got, err := os.Readlink(target)
	require.NoError(t, err)
	require.Equal(t, src, got)
	require.NoFileExists(t, target+".replaced")
}

func TestUnlinkTiUPRestoresBackup(t *testing.T) {
	home := t.TempDir()
	target := filepath.Join(home, "bin", "tiup")
	v1 := filepath.Join(home, "components", "tiup", "v1", "tiup")
	writeFile(t, target, "orig")
	writeFile(t, v1, "v1")
	require.NoError(t, linkBinary("tiup", v1, target))

	var restore bool
	require.NoError(t, unlinkBinary("tiup", v1, target, func(_ string, r bool) error {
		restore = r
		return nil
	}))
	require.True(t, restore)
	fi, err := os.Lstat(target)
	require.NoError(t, err)
	require.True(t, fi.Mode().IsRegular())
	b, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "orig", string(b))
	require.NoFileExists(t, target+".old")
}

func TestUnlinkRefusesRegularFileAndMissing(t *testing.T) {
	home := t.TempDir()
	target := filepath.Join(home, "bin", "tiup")
	writeFile(t, target, "orig")

	err := unlinkBinary("tiup", "unused", target, yes)
	require.ErrorContains(t, err, "not a symlink")
	b, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "orig", string(b))

	require.Error(t, unlinkBinary("tiup", "unused", filepath.Join(home, "bin", "nope"), yes))
}

func TestUnlinkAbortKeepsSymlink(t *testing.T) {
	home := t.TempDir()
	target := filepath.Join(home, "bin", "tiup")
	v1 := filepath.Join(home, "components", "tiup", "v1", "tiup")
	writeFile(t, target, "orig")
	writeFile(t, v1, "v1")
	require.NoError(t, linkBinary("tiup", v1, target))

	require.Error(t, unlinkBinary("tiup", v1, target, func(string, bool) error { return errors.New("abort") }))
	_, err := os.Readlink(target)
	require.NoError(t, err)
	require.FileExists(t, target+".old")
}

func TestUnlinkTiUPWithoutBackupRemovesSymlink(t *testing.T) {
	home := t.TempDir()
	target := filepath.Join(home, "bin", "tiup")
	v1 := filepath.Join(home, "components", "tiup", "v1", "tiup")
	writeFile(t, v1, "v1")
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
	require.NoError(t, os.Symlink(v1, target))

	var restore bool
	require.NoError(t, unlinkBinary("tiup", v1, target, func(_ string, r bool) error {
		restore = r
		return nil
	}))
	require.False(t, restore)
	require.NoFileExists(t, target)
	require.FileExists(t, v1)
}

func TestUnlinkOtherComponentIgnoresBackup(t *testing.T) {
	home := t.TempDir()
	target := filepath.Join(home, "bin", "foo")
	src := filepath.Join(home, "components", "foo", "v1", "foo")
	writeFile(t, src, "v1")
	writeFile(t, target+".old", "stale")
	require.NoError(t, os.Symlink(src, target))

	require.NoError(t, unlinkBinary("foo", src, target, yes))
	require.NoFileExists(t, target)
	require.FileExists(t, target+".old")
}

func TestLinkTiUPKeepsExistingBackupOverRegularTarget(t *testing.T) {
	home := t.TempDir()
	target := filepath.Join(home, "bin", "tiup")
	v1 := filepath.Join(home, "components", "tiup", "v1", "tiup")
	v2 := filepath.Join(home, "components", "tiup", "v2", "tiup")
	writeFile(t, target, "orig")
	writeFile(t, v1, "v1")
	writeFile(t, v2, "v2")

	require.NoError(t, linkBinary("tiup", v1, target))
	// Something external replaces the symlink with a regular file.
	require.NoError(t, os.Remove(target))
	writeFile(t, target, "external")

	require.NoError(t, linkBinary("tiup", v2, target))
	got, err := os.Readlink(target)
	require.NoError(t, err)
	require.Equal(t, v2, got)
	b, err := os.ReadFile(target + ".old")
	require.NoError(t, err)
	require.Equal(t, "orig", string(b))
	require.NoFileExists(t, target+".replaced")
}

func TestUnlinkOtherComponentRemovesRegularFile(t *testing.T) {
	home := t.TempDir()
	target := filepath.Join(home, "bin", "foo")
	writeFile(t, target, "orig")

	require.NoError(t, unlinkBinary("foo", "unused", target, yes))
	require.NoFileExists(t, target)
}
