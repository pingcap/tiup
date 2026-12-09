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

package manager

import (
	"bytes"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pingcap/errors"
	"github.com/pingcap/tiup/pkg/cluster/spec"
	"github.com/pingcap/tiup/pkg/set"
	"gopkg.in/ini.v1"
)

// grafanaDetachDir records one location — a directory occupied by a detached
// Grafana instance or still managed by a lifecycle operation, or a file the
// instance keeps there (Grafana's SQLite database). kind only labels the
// path in error messages ("deploy", "paths.data", "database.url", ...).
type grafanaDetachDir struct {
	cluster string
	node    string
	kind    string
	path    string
	hidden  bool // the value is not printed, see grafanaDetachValueShown
}

// grafanaDetachHiddenValue replaces, in what the check prints, the value of a
// setting that may hold something other than a location.
const grafanaDetachHiddenValue = "(value not shown, as it may hold credentials)"

// describe names the location for a message.
func (d grafanaDetachDir) describe() string {
	if d.hidden {
		return d.kind + " " + grafanaDetachHiddenValue
	}
	return fmt.Sprintf("%s %q", d.kind, d.path)
}

// grafanaDetachUnresolved is a Grafana setting whose location the directory
// check could not tell. It is reported to the operator, who judges it. value
// is what was recorded, and is left empty for a setting whose value is not
// shown (grafanaDetachValueShown).
type grafanaDetachUnresolved struct {
	cluster string
	node    string
	setting string
	value   string
	reason  string
}

// grafanaDetachValueShown reports whether the value of a Grafana setting is
// printed by the check, in its warning and in an overlap error alike. That is
// so for paths.* and database.path only: the value of any other setting may be
// something else, a password say, which is not TiUP's to print. Such a setting
// is named without its value.
func grafanaDetachValueShown(key string) bool {
	switch key {
	case "paths.data", "paths.logs", "paths.plugins", "paths.provisioning", "database.path":
		return true
	}
	return false
}

// grafanaDetachHostKey returns the key under which the same-host directory
// check groups paths: the same IPv6 machine can be spelled compressed or
// expanded (and an IPv4-mapped literal duplicates its IPv4 form), and
// different spellings must not split one machine into two comparison
// groups, or the overlap check would silently skip it. Hostname aliases of
// one machine stay outside what a local check can resolve.
func grafanaDetachHostKey(host string) string {
	return spec.HostKey(host)
}

// validateGrafanaDetachDirs rejects a detach whose Grafana directories overlap
// any directory TiUP still manages, and reports the Grafana settings whose
// location it could not tell.
//
// Detach promises that remote files are left untouched, but later lifecycle
// operations keep cleaning up recorded directories through a shell: destroy
// and scale-in remove deploy/data/log directories, reload and upgrade rewrite
// deploy directories, and a monitored host is cleaned up once its last managed
// component is gone. A directory shared between a detached Grafana and any
// managed instance would eventually be deleted or overwritten, breaking that
// promise. The check therefore covers every cluster in this profile, not just
// the one being detached: the same host can be managed by several clusters,
// and destroying any of them runs the cleanup. Hosts are compared through
// grafanaDetachHostKey.
//
// What TiUP may still delete or rewrite is known from its own code: destroy,
// scale-in, clean and `tls disable --clean-certificate`, which
// TestDetachCheckCoversWhatTiUPDeletes runs against this check. The paths
// TiUP records for them must be absolute literals, and a detach is refused
// while one is not: a relative path resolves against the remote login home,
// which the metadata does not record, and the operator can set the record
// straight with edit-config alone. A Grafana setting is another matter, for
// Grafana reads its settings in ways that are not worth following one by one;
// one the check cannot place is reported instead, for the operator to judge
// (grafanaDetachConfigDirs). Remote symlinks and mounts are invisible here,
// and a deployment made after the detach is not known yet; the operator is
// asked to verify the actual layout for those.
func validateGrafanaDetachDirs(specManager *spec.SpecManager, name string, postDetach *spec.ClusterMeta, targets []spec.Instance) ([]grafanaDetachUnresolved, error) {
	// Collect the directories the detached instances occupy, grouped by
	// manage host. These are the paths TiUP must never touch again.
	protected := make(map[string][]grafanaDetachDir)
	var unresolved []grafanaDetachUnresolved
	for _, instance := range targets {
		dirs, unplaced, err := grafanaDetachInstanceDirs(name, postDetach, instance, false)
		if err != nil {
			return nil, err
		}
		host := grafanaDetachHostKey(instance.GetManageHost())
		protected[host] = append(protected[host], dirs...)
		unresolved = append(unresolved, unplaced...)
	}
	// Collect the directories TiUP may still clean up or rewrite on those
	// hosts, from every cluster in the profile. The detached cluster
	// contributes the post-detach topology passed in; the others are loaded
	// from disk.
	names, err := specManager.List()
	if err != nil {
		return nil, err
	}
	for _, cluster := range names {
		metadata := postDetach
		if cluster != name {
			metadata = &spec.ClusterMeta{}
			if err := specManager.Metadata(cluster, metadata); err != nil {
				return nil, errors.Annotatef(err, "cannot check directories recorded for cluster %q in this profile", cluster)
			}
		}
		if metadata.Topology == nil {
			return nil, errors.Errorf("cannot check directories: cluster %q has no topology in its metadata", cluster)
		}
		// Instance directories of every component deployed on the affected
		// hosts, with what their settings place outside them: Grafana's
		// locations, or a TiFlash remote cache (grafanaDetachInstanceDirs).
		managed := make(map[string][]grafanaDetachDir)
		for _, component := range metadata.Topology.ComponentsByStartOrder() {
			for _, instance := range component.Instances() {
				host := grafanaDetachHostKey(instance.GetManageHost())
				if len(protected[host]) == 0 {
					continue
				}
				dirs, unplaced, err := grafanaDetachInstanceDirs(cluster, metadata, instance, true)
				if err != nil {
					return nil, err
				}
				managed[host] = append(managed[host], dirs...)
				unresolved = append(unresolved, unplaced...)
			}
		}
		// Monitored (node_exporter / blackbox_exporter) directories on the
		// affected hosts; they belong to no instance. DestroyMonitored runs
		// whenever the last instance destroyed on a manage host does not
		// ignore exporters, so one non-ignoring instance keeps the host's
		// monitored directories in play; do not skip the host just because
		// some other instance on it ignores them.
		agentHosts := set.NewStringSet()
		metadata.Topology.IterInstance(func(inst spec.Instance) {
			if !inst.IgnoreMonitorAgent() {
				agentHosts.Insert(grafanaDetachHostKey(inst.GetManageHost()))
			}
		})
		for host := range agentHosts {
			if len(protected[host]) == 0 {
				continue
			}
			dirs, err := grafanaDetachMonitoredDirs(cluster, metadata)
			if err != nil {
				return nil, err
			}
			managed[host] = append(managed[host], dirs...)
		}
		// Reject if any protected directory equals, contains, or is contained
		// in a managed directory on the same host.
		for host, dirs := range managed {
			for _, dir := range dirs {
				for _, target := range protected[host] {
					if grafanaDetachPathsOverlap(target.path, dir.path) {
						return nil, errors.Errorf("cannot detach Grafana %s: %s overlaps cluster %q node %s %s on host %s", target.node, target.describe(), dir.cluster, dir.node, dir.describe(), host)
					}
				}
			}
		}
	}
	return unresolved, nil
}

// grafanaDetachInstanceDirs returns the locations occupied by one instance:
// deploy, log and (possibly multiple) data directories, plus the
// component-specific overrides that live outside them, such as the locations
// Grafana's settings name (grafanaDetachConfigDirs), or the TiFlash remote
// cache dir. Along come the Grafana settings whose location could not be told.
//
// retained says whether TiUP keeps operating on the instance after the
// detach, as it does for every instance but the ones handed over. Only then
// is a data or log directory taken as a list as well: clean splits it at
// commas and removes what lies below each directory listed, so the list must
// be made of absolute literals without a gap. The directories of a detached
// instance are only what TiUP recorded, each one path.
func grafanaDetachInstanceDirs(cluster string, metadata *spec.ClusterMeta, instance spec.Instance, retained bool) ([]grafanaDetachDir, []grafanaDetachUnresolved, error) {
	id := instance.ID()
	// Every recorded path must be an absolute literal before anything else:
	// lifecycle cleanup passes the recorded values to an unquoted shell, a
	// relative value would resolve against the remote login home, which the
	// metadata does not record, and spec.Abs()/filepath.Clean() would
	// normalize away the whitespace and dot segments the shell still acts
	// on. Metadata saved by deploy and scale-out always satisfies this
	// (spec.ExpandRelativeDir runs before saving); in practice this only
	// rejects values introduced later through edit-config.
	for _, dir := range []struct{ kind, raw string }{
		{"deploy", instance.DeployDir()},
		{"log", instance.LogDir()},
	} {
		if dir.raw == "" { // nothing recorded, nothing for cleanup to delete
			continue
		}
		if err := grafanaDetachValidateRecordedPath(cluster, id, dir.kind, dir.raw); err != nil {
			return nil, nil, err
		}
	}
	dirs := []grafanaDetachDir{
		{cluster: cluster, node: id, kind: "deploy", path: spec.Abs(metadata.User, instance.DeployDir())},
		{cluster: cluster, node: id, kind: "log", path: spec.Abs(metadata.User, instance.LogDir())},
	}
	if !retained {
		for _, dir := range spec.MultiDirAbs(metadata.User, instance.DataDir()) {
			dirs = append(dirs, grafanaDetachDir{cluster: cluster, node: id, kind: "data", path: dir})
		}
	}
	for _, list := range []struct{ kind, raw string }{
		{"data", instance.DataDir()},
		{"log", instance.LogDir()},
	} {
		listed := strings.Contains(list.raw, ",")
		if !retained || list.raw == "" || (list.kind == "log" && !listed) {
			// No directory recorded; or a log directory that is one path, the
			// entry above, already checked as recorded.
			continue
		}
		for raw := range strings.SplitSeq(list.raw, ",") {
			if raw == "" {
				return nil, nil, errors.Errorf("cannot check cluster %q node %s %s directory %q: an empty element in the list would reach clean as a path relative to the remote login home, which this check cannot know; remove it with `tiup cluster edit-config %s` before detaching", cluster, id, list.kind, list.raw, cluster)
			}
			if err := grafanaDetachValidateRecordedPath(cluster, id, list.kind, raw); err != nil {
				return nil, nil, err
			}
		}
		// A data directory is a list. A log directory is one path, the entry
		// above, which deploy creates and destroy and scale-in remove, and
		// which clean splits at commas: the listed directories are compared
		// as well.
		if list.kind == "data" || listed {
			for _, dir := range spec.MultiDirAbs(metadata.User, list.raw) {
				dirs = append(dirs, grafanaDetachDir{cluster: cluster, node: id, kind: list.kind, path: dir})
			}
		}
	}
	var unresolved []grafanaDetachUnresolved
	switch instance.ComponentName() {
	case spec.ComponentGrafana:
		// What Grafana runs with, as the writer of grafana.ini takes it too.
		grafana := instance.(*spec.GrafanaInstance).InstanceSpec.(*spec.GrafanaSpec)
		settings, unplaced := grafanaDetachConfigDirs(cluster, id, grafana.MergedConfig(metadata.Topology.GetGrafanaConfig()))
		dirs = append(dirs, settings...)
		unresolved = append(unresolved, unplaced...)
	case spec.ComponentTiFlash:
		config := instance.(*spec.TiFlashInstance).InstanceSpec.(*spec.TiFlashSpec).Config
		if value, found := config[spec.TiFlashRemoteCacheDir]; found {
			dir, ok := value.(string)
			if !ok {
				return nil, nil, errors.Errorf("cannot determine cluster %q node %s %s directory: the recorded value is not a plain string, which lifecycle cleanup would fail on; fix it with `tiup cluster edit-config %s` before detaching", cluster, id, spec.TiFlashRemoteCacheDir, cluster)
			}
			if err := grafanaDetachValidateRecordedPath(cluster, id, spec.TiFlashRemoteCacheDir, dir); err != nil {
				return nil, nil, err
			}
			dirs = append(dirs, grafanaDetachDir{cluster: cluster, node: id, kind: spec.TiFlashRemoteCacheDir, path: dir})
		}
	}
	for i := range dirs {
		dirs[i].path = filepath.Clean(dirs[i].path)
	}
	return dirs, unresolved, nil
}

// grafanaDetachConfigDirs returns the locations a Grafana instance keeps files
// in beyond its own directories, as far as its settings tell, along with the
// settings whose location it could not tell. Those are left to the operator,
// who is warned about them, rather than refused: telling every one would mean
// following each way Grafana has of reading a setting. config is what Grafana
// runs with: the global settings overridden by the instance's own.
//
// A setting is read the way Grafana reads it, from the INI file TiUP writes
// with the same library (grafanaSettingAsRead), and then:
//
//   - paths.* and the database location place Grafana's own state, and are
//     followed only where the value is a plain path (grafanaDetachPlainPath).
//     Nothing reads anything into those: not the INI file, not a $ expression,
//     not the URI SQLite is given for the database. A plain relative
//     database.path lies below paths.data, and a database url with another
//     scheme addresses an external database. Anything else in those settings
//     is returned as not placed.
//   - Any other setting is followed where its value is an absolute path, and
//     no further. The path is protected whether or not the setting names a
//     location, which costs nothing and covers a log file or a certificate
//     without listing settings. The rest of such a setting is left out on
//     purpose and not reported: most of them hold no location at all, a
//     password say. A setting of that kind is never printed with its value,
//     not in the warning and not in an overlap error (grafanaDetachValueShown).
//
// A relative database.path that stays inside gets no entry of its own: TiUP
// starts Grafana in its deploy directory, with its home path below it
// (embed/templates/scripts/run_grafana.sh.tpl), which is where such a path
// resolves.
//
// Left out as well: whatever Grafana takes from its environment or command
// line, for the unit and the start script TiUP writes provide none. Either
// means Grafana is started in a way the metadata does not record.
func grafanaDetachConfigDirs(cluster, id string, config map[string]string) ([]grafanaDetachDir, []grafanaDetachUnresolved) {
	var dirs []grafanaDetachDir
	var unresolved []grafanaDetachUnresolved
	cannotPlace := func(key, reason string) {
		value := ""
		if grafanaDetachValueShown(key) {
			value = config[key]
		}
		unresolved = append(unresolved, grafanaDetachUnresolved{cluster, id, key, value, reason})
	}
	setting := func(key, path string) grafanaDetachDir {
		return grafanaDetachDir{cluster: cluster, node: id, kind: key, path: path, hidden: !grafanaDetachValueShown(key)}
	}
	for _, key := range slices.Sorted(maps.Keys(config)) {
		read, ok := grafanaSettingAsRead(config[key])
		switch key {
		case "paths.data", "paths.logs", "paths.plugins", "paths.provisioning":
			switch {
			case !ok:
				cannotPlace(key, "grafana.ini cannot hold it as recorded")
			case strings.HasSuffix(config[key], `\`):
				cannotPlace(key, "it ends in a backslash, which grafana.ini continues with the next line")
			case read == "":
				// Grafana's default lies below the deploy directory.
			case grafanaDetachPlainPath(read) && filepath.IsAbs(read):
				dirs = append(dirs, setting(key, read))
			default:
				cannotPlace(key, "it is not a plain absolute path")
			}
			continue
		case "database.path", "database.url", "database.connection_string":
			plain, absolute := grafanaDetachPlainPath(read), filepath.IsAbs(read)
			switch {
			case !ok:
				cannotPlace(key, "grafana.ini cannot hold it as recorded")
			case strings.HasSuffix(config[key], `\`):
				cannotPlace(key, "it ends in a backslash, which grafana.ini continues with the next line")
			case read == "":
				// Unset keeps Grafana's default database below paths.data.
			case key == "database.url" && grafanaDetachExternalURL(read):
				// mysql://, postgres:// and friends address an external
				// database server: there is no local file to protect.
			case plain && absolute:
				dirs = append(dirs, setting(key, read))
			case key == "database.path" && plain && filepath.IsLocal(read):
				// Grafana resolves it below paths.data, which is protected
				// above or left at its default below the deploy directory.
			default:
				cannotPlace(key, "it is not a plain path")
			}
			continue
		}
		// Any other setting: an absolute path is protected as written, since no
		// shell of TiUP's is ever handed it. The root alone names no place:
		// protecting it would overlap every directory of the host. A value that
		// ends in a backslash is continued with the next line of grafana.ini,
		// which the round trip above does not have, and is not followed.
		if ok && filepath.IsAbs(read) && filepath.Clean(read) != "/" && !strings.HasSuffix(config[key], `\`) {
			dirs = append(dirs, setting(key, read))
		}
	}
	return dirs, unresolved
}

// grafanaSettingAsRead returns a Grafana setting as Grafana reads it. TiUP
// writes the setting into grafana.ini with gopkg.in/ini.v1, and Grafana reads
// the file with the same library, so the same round trip is made here rather
// than a guess at what the format does: a value in quotes comes back without
// them. ok is false when the library cannot take the value.
func grafanaSettingAsRead(value string) (read string, ok bool) {
	setting := ini.Empty()
	setting.Section("section").Key("key").SetValue(value)
	var written bytes.Buffer
	if _, err := setting.WriteTo(&written); err != nil {
		return "", false
	}
	parsed, err := ini.Load(written.Bytes())
	if err != nil {
		return "", false
	}
	return parsed.Section("section").Key("key").Value(), true
}

// grafanaDetachPlainPath reports whether path is made of letters, digits and
// the characters / . _ - + = @ only.
func grafanaDetachPlainPath(path string) bool {
	if path == "" {
		return false
	}
	for _, r := range path {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', strings.ContainsRune(`/._-+=@`, r):
		default:
			return false
		}
	}
	return true
}

// grafanaDetachExternalURL reports whether value is a URL that addresses a
// database server elsewhere. A SQLite URL is not one: it names a local file.
func grafanaDetachExternalURL(value string) bool {
	scheme, _, found := strings.Cut(value, "://")
	return found && !strings.EqualFold(scheme, "sqlite") && !strings.EqualFold(scheme, "sqlite3")
}

// grafanaDetachMonitoredDirs returns the deploy/data/log directories of the
// monitored components on one host; DestroyMonitored removes them once the
// host's last managed component is gone.
func grafanaDetachMonitoredDirs(cluster string, metadata *spec.ClusterMeta) ([]grafanaDetachDir, error) {
	options := metadata.Topology.MonitoredOptions
	// Same recorded-path rule as for instances: DestroyMonitored passes these
	// options to an unquoted shell, too.
	for _, dir := range []struct{ kind, raw string }{
		{"monitored deploy", options.DeployDir},
		{"monitored data", options.DataDir},
		{"monitored log", options.LogDir},
	} {
		if dir.raw == "" { // nothing recorded, nothing for cleanup to delete
			continue
		}
		if err := grafanaDetachValidateRecordedPath(cluster, "monitor", dir.kind, dir.raw); err != nil {
			return nil, err
		}
	}
	dirs := []grafanaDetachDir{
		{cluster: cluster, node: "monitor", kind: "monitored deploy", path: options.DeployDir},
		{cluster: cluster, node: "monitor", kind: "monitored data", path: options.DataDir},
		{cluster: cluster, node: "monitor", kind: "monitored log", path: options.LogDir},
	}
	kept := make([]grafanaDetachDir, 0, len(dirs))
	for _, dir := range dirs {
		if dir.path == "" {
			continue
		}
		dir.path = filepath.Clean(dir.path)
		kept = append(kept, dir)
	}
	return kept, nil
}

// grafanaDetachValidateRecordedPath rejects recorded path values that this
// local check cannot map to one definite location: a relative value resolves
// against the remote login home, which the metadata does not record (an
// account provisioned outside TiUP can have any home, root's is /root), and
// whitespace or shell metacharacters reach lifecycle cleanup's unquoted
// shell. Metadata saved by deploy and scale-out is always absolute
// (spec.ExpandRelativeDir runs before saving), so in practice this only
// rejects values introduced later through edit-config.
func grafanaDetachValidateRecordedPath(cluster, node, kind, raw string) error {
	if !filepath.IsAbs(raw) {
		return errors.Errorf("cannot determine cluster %q node %s %s path %q locally: a relative path resolves against the remote login home, which this check cannot know; record an absolute literal path with `tiup cluster edit-config %s` before detaching", cluster, node, kind, raw, cluster)
	}
	if strings.ContainsAny(raw, "~$\x00\r\n\t *?[]`;&|<>\\\"'(){}!") {
		return errors.Errorf("cannot check cluster %q node %s %s path %q locally: whitespace or shell metacharacters in it would reach lifecycle cleanup's shell unquoted; record a plain literal path with `tiup cluster edit-config %s` before detaching", cluster, node, kind, raw, cluster)
	}
	return nil
}

// grafanaDetachPathsOverlap reports whether first and second denote the same
// directory or one of them contains the other. Both directions matter: a
// managed directory inside the detached one will be removed by a future
// scale-in, and a detached directory inside a managed one is removed with it
// by a future destroy or scale-in of that instance.
func grafanaDetachPathsOverlap(first, second string) bool {
	first, second = filepath.Clean(first), filepath.Clean(second)
	return first == second ||
		strings.HasPrefix(first, strings.TrimRight(second, string(filepath.Separator))+string(filepath.Separator)) ||
		strings.HasPrefix(second, strings.TrimRight(first, string(filepath.Separator))+string(filepath.Separator))
}
