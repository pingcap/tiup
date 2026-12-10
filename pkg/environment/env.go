// Copyright 2020 PingCAP, Inc.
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
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/pingcap/errors"
	"github.com/pingcap/tiup/pkg/localdata"
	"github.com/pingcap/tiup/pkg/repository"
	"github.com/pingcap/tiup/pkg/repository/v1manifest"
	"github.com/pingcap/tiup/pkg/utils"
	"go.uber.org/zap"
	"golang.org/x/mod/semver"
)

var (
	// ErrInstallFirst indicates that a component/version is not installed
	ErrInstallFirst = errors.New("component not installed")
)

// EnvList is the canonical allowlist of environment variables TiUP will print or expose.
// Keep this list as the single source of truth for env visibility.
var EnvList = []string{
	// Core locations and versions
	localdata.EnvNameHome,
	localdata.EnvNameWorkDir,
	localdata.EnvNameUserInputVersion,
	localdata.EnvNameTiUPVersion,

	// Telemetry identifiers and status
	localdata.EnvNameTelemetryStatus,
	localdata.EnvNameTelemetryUUID,
	localdata.EnvNameTelemetryEventUUID,
	localdata.EnvNameTelemetrySecret,

	// Component/instance directories
	localdata.EnvNameInstanceDataDir,
	localdata.EnvNameComponentDataDir,
	localdata.EnvNameComponentInstallDir,

	// SSH and copy tools configuration
	localdata.EnvNameSSHPassPrompt,
	localdata.EnvNameNativeSSHClient,
	localdata.EnvNameSSHPath,
	localdata.EnvNameSCPPath,

	// Misc runtime controls
	localdata.EnvNameKeepSourceTarget,
	localdata.EnvNameMirrorSyncScript,
	localdata.EnvNameLogPath,
	localdata.EnvNameDebug,
	localdata.EnvTag,
}

// WhitelistedEnvs returns only the environment variables defined in EnvList,
// formatted as KEY=VALUE strings. Empty values are omitted.
func WhitelistedEnvs() []string {
	var envs []string
	for _, key := range EnvList {
		if val := os.Getenv(key); val != "" {
			envs = append(envs, fmt.Sprintf("%s=%s", key, val))
		}
	}
	return envs
}

// Mirror return mirror of tiup.
// If it's not defined, it will use "https://tiup-mirrors.pingcap.com/".
func Mirror() string {
	profile := localdata.InitProfile()
	cfg := profile.Config

	reset := func(m string) {
		os.Setenv(repository.EnvMirrors, m)
		if err := profile.ResetMirror(m, ""); err != nil {
			fmt.Fprintf(os.Stderr, "WARNING: reset mirror failed, %s\n", err.Error())
		}
	}

	m := os.Getenv(repository.EnvMirrors)
	if m != "" {
		if cfg.Mirror != m {
			fmt.Fprintf(os.Stderr, `WARNING: both mirror config (%s)
and TIUP_MIRRORS (%s) have been set.
Setting mirror to TIUP_MIRRORS (%s)
`, cfg.Mirror, m, m)
			reset(m)
		}
		return m
	} else if cfg.Mirror != "" {
		os.Setenv(repository.EnvMirrors, cfg.Mirror)
		return cfg.Mirror
	}

	return repository.DefaultMirror
}

// Environment is the user's fundamental configuration including local and remote parts.
type Environment struct {
	// profile represents the TiUP local profile
	profile *localdata.Profile
	// repo represents the components repository of TiUP, it can be a
	// local file system or a HTTP URL
	v1Repo repository.Repository
}

// InitEnv creates a new Environment object configured using env vars and defaults.
func InitEnv(options repository.Options, mOpt repository.MirrorOptions) (*Environment, error) {
	if env := GlobalEnv(); env != nil {
		return env, nil
	}

	initRepo := time.Now()
	profile := localdata.InitProfile()

	// Initialize the repository
	// Replace the mirror if some sub-commands use different mirror address
	mirrorAddr := Mirror()
	mirror := repository.NewMirror(mirrorAddr, mOpt)
	if err := mirror.Open(); err != nil {
		return nil, err
	}

	var v1repo *repository.V1Repository
	var err error

	var local v1manifest.LocalManifests
	local, err = v1manifest.NewManifests(profile)
	if err != nil {
		return nil, errors.Annotatef(err, "initial repository from mirror(%s) failed", mirrorAddr)
	}
	v1repo = repository.NewV1Repo(mirror, options, local)

	zap.L().Debug("Initialize repository finished", zap.Duration("duration", time.Since(initRepo)))

	return &Environment{profile, v1repo}, nil
}

// V1Repository returns the initialized v1 repository
func (env *Environment) V1Repository() repository.Repository {
	return env.v1Repo
}

// Profile returns the profile of local data
func (env *Environment) Profile() *localdata.Profile {
	return env.profile
}

// Close release resource of env.
func (env *Environment) Close() error {
	if env == nil {
		return nil
	}

	if repo := env.V1Repository(); repo != nil {
		if err := repo.Mirror().Close(); err != nil {
			return err
		}
	}

	return nil
}

// SetProfile exports for test
func (env *Environment) SetProfile(p *localdata.Profile) {
	env.profile = p
}

// LocalPath returns the local path absolute path
func (env *Environment) LocalPath(path ...string) string {
	return env.profile.Path(filepath.Join(path...))
}

// UpdateComponents updates or installs all components described by specs.
func (env *Environment) UpdateComponents(specs []string, nightly, force bool) error {
	var v1specs []repository.ComponentSpec
	for _, spec := range specs {
		component, v := ParseCompVersion(spec)
		if v == "" && nightly {
			v = utils.NightlyVersionAlias
		}
		v1specs = append(v1specs, repository.ComponentSpec{ID: component, Version: v.String(), Force: force})
	}
	return env.v1Repo.UpdateComponents(v1specs)
}

// SelfUpdate updates TiUP.
func (env *Environment) SelfUpdate() error {
	if err := env.v1Repo.DownloadTiUP(env.LocalPath("bin")); err != nil {
		return err
	}

	// Cover the root.json from tiup.bar.gz
	return localdata.InitProfile().ResetMirror(Mirror(), "")
}

// SelectInstalledVersion selects the installed versions and the latest release version
// will be chosen if there is an empty version
func (env *Environment) SelectInstalledVersion(component string, ver utils.Version) (utils.Version, error) {
	installed, err := env.Profile().InstalledVersions(component)
	if err != nil {
		return ver, err
	}

	versions := []string{}
	for _, v := range installed {
		vi, err := env.v1Repo.LocalComponentVersion(component, v, true)
		if errors.Cause(err) == repository.ErrUnknownVersion {
			continue
		}
		if err != nil {
			return ver, err
		}
		if vi.Yanked {
			continue
		}
		versions = append(versions, v)
	}
	// Reverse sort: v5.0.0-rc,v5.0.0-nightly-20210305,v4.0.11
	sort.Slice(versions, func(i, j int) bool {
		return semver.Compare(versions[i], versions[j]) > 0
	})

	errInstallFirst := errors.Annotatef(ErrInstallFirst, "use `tiup install %s` to install component `%s` first", component, component)
	if !ver.IsEmpty() {
		errInstallFirst = errors.Annotatef(ErrInstallFirst, "use `tiup install %s:%s` to install specified version", component, ver.String())
	}

	if ver.IsEmpty() || string(ver) == utils.NightlyVersionAlias {
		var selected utils.Version
		for _, v := range versions {
			// only select nightly for nightly
			if (string(ver) == utils.NightlyVersionAlias) != utils.Version(v).IsNightly() {
				continue
			}
			if semver.Prerelease(v) == "" {
				return utils.Version(v), nil
			}
			// select prerelease version when there is only prelease version on local
			if selected.IsEmpty() {
				selected = utils.Version(v)
			}
		}
		if !selected.IsEmpty() {
			return selected, nil
		}
	} else {
		for _, v := range versions {
			if utils.Version(v) == ver {
				return ver, nil
			}
		}
	}
	return ver, errInstallFirst
}

// BinaryPath return the installed binary path.
func (env *Environment) BinaryPath(component string, ver utils.Version) (string, error) {
	installPath, err := env.profile.ComponentInstalledPath(component, ver)
	if err != nil {
		return "", err
	}

	return env.v1Repo.BinaryPath(installPath, component, ver.String())
}

// Link add soft link to $TIUP_HOME/bin/
func (env *Environment) Link(component string, version utils.Version) error {
	version, err := env.SelectInstalledVersion(component, version)
	if err != nil {
		return err
	}
	binPath, err := env.BinaryPath(component, version)
	if err != nil {
		return err
	}

	fmt.Printf("package %s provides these executables: %s\n", component, filepath.Base(binPath))
	return linkBinary(component, binPath, env.LocalPath("bin", filepath.Base(binPath)))
}

// linkBinary symlinks target to binPath.
//
// A regular `tiup` binary at target is kept as target+".old" after linking, so
// that `tiup unlink tiup` can restore it; otherwise TiUP would be gone. Any
// other existing target is only a temporary backup, dropped on success and
// restored on failure.
func linkBinary(component, binPath, target string) error {
	backup := target + ".old"
	fi, err := os.Lstat(target)
	switch {
	case os.IsNotExist(err):
		return os.Symlink(binPath, target)
	case err != nil:
		return err
	}

	// An existing symlink (e.g. from a previous `tiup link tiup:<ver>`) must
	// never replace the persistent backup, so it only uses a temporary path.
	// An existing backup is never overwritten: it holds the original binary.
	keep := component == "tiup" && fi.Mode().IsRegular()
	if keep {
		if _, err := os.Lstat(backup); err == nil {
			keep = false
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	moved := backup
	if !keep {
		moved = target + ".replaced"
	}
	if err := os.Rename(target, moved); err != nil {
		fmt.Printf("Backup of `%s` to `%s` failed.\n", target, moved)
		return err
	}
	if err := os.Symlink(binPath, target); err != nil {
		_ = os.Rename(moved, target)
		return err
	}
	if !keep {
		_ = os.Remove(moved)
	}
	return nil
}

// Unlink removes the symlink created by Link. For `tiup` the binary saved by
// Link is restored. confirm is called before anything is changed, with
// restore telling whether a backup will be restored.
func (env *Environment) Unlink(component string, version utils.Version, confirm func(target string, restore bool) error) error {
	version, err := env.SelectInstalledVersion(component, version)
	if err != nil {
		return err
	}
	binPath, err := env.BinaryPath(component, version)
	if err != nil {
		return err
	}

	return unlinkBinary(component, binPath, env.LocalPath("bin", filepath.Base(binPath)), confirm)
}

func unlinkBinary(component, binPath, target string, confirm func(target string, restore bool) error) error {
	fi, err := os.Lstat(target)
	if err != nil {
		return err
	}
	if component == "tiup" && fi.Mode()&os.ModeSymlink == 0 {
		return errors.Errorf("`%s` is not a symlink created by `tiup link`, refuse to remove it", target)
	}

	backup := target + ".old"
	restore := false
	if component == "tiup" {
		if bfi, err := os.Lstat(backup); err == nil && bfi.Mode().IsRegular() {
			restore = true
		}
	}
	if err := confirm(target, restore); err != nil {
		return err
	}

	if restore {
		// Rename replaces the symlink atomically, the backup is never lost.
		return os.Rename(backup, target)
	}
	if err := os.Remove(target); err != nil {
		return err
	}
	if component == "tiup" {
		fmt.Printf("No backup of the previous tiup binary was found, recover it with:\n  cp %s %s\n", binPath, target)
	}
	return nil
}

// ParseCompVersion parses component part from <component>[:version] specification
func ParseCompVersion(spec string) (string, utils.Version) {
	if strings.Contains(spec, ":") {
		parts := strings.SplitN(spec, ":", 2)
		return parts[0], utils.Version(parts[1])
	}
	return spec, ""
}
