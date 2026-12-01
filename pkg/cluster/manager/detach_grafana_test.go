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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pingcap/tiup/pkg/cluster/spec"
	logprinter "github.com/pingcap/tiup/pkg/logger/printer"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func newGrafanaDetachTestManager(t *testing.T) *Manager {
	t.Helper()
	t.Setenv("TIUP_COMPONENT_DATA_DIR", t.TempDir())
	require.NoError(t, spec.Initialize("cluster"))
	return NewManager("tidb", spec.GetSpecManager(), logprinter.NewLogger(""))
}

func grafanaDetachTestMetadata(t *testing.T) *spec.ClusterMeta {
	t.Helper()
	metadata := &spec.ClusterMeta{User: "tidb", Version: "v8.5.6", Topology: &spec.Specification{}}
	require.NoError(t, yaml.Unmarshal([]byte(`
global:
  user: tidb
component_versions:
  grafana: v8.5.6
server_configs:
  tidb:
    log.level: warn
pd_servers:
  - host: n1
  - host: n3
  - host: n4
tidb_servers:
  - host: n1
tikv_servers:
  - host: n1
tiflash_servers:
  - host: n3
monitoring_servers:
  - host: n1
grafana_servers:
  - host: n1
    port: 3000
    patched: true
    config:
      log.file.level: debug
  - host: n2
    port: 3001
    patched: true
`), metadata.Topology))
	// Deploy and scale-out expand relative directories to absolute paths
	// before saving; only edit-config can leave relative values behind.
	spec.ExpandRelativeDir(metadata.Topology)
	return metadata
}

func TestDetachGrafanaPreservesMetadata(t *testing.T) {
	for _, tc := range []struct {
		name  string
		nodes []string
		keep  int
	}{
		{"subset and duplicates", []string{" n1:3000 ", "n1:3000"}, 1},
		{"all", []string{"n1:3000", "n2:3001"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newGrafanaDetachTestManager(t)
			require.NoError(t, spec.SaveClusterMeta("test", grafanaDetachTestMetadata(t)))
			before, err := spec.ClusterMetadata("test")
			require.NoError(t, err)
			original, err := os.ReadFile(m.specManager.Path("test", "meta.yaml"))
			require.NoError(t, err)
			want := *before
			wantTopology := *before.Topology
			want.Topology = &wantTopology
			want.Topology.Grafanas = before.Topology.Grafanas[len(before.Topology.Grafanas)-tc.keep:]
			if tc.keep == 0 {
				want.Topology.Grafanas = nil
			}

			require.NoError(t, m.DetachGrafana("test", tc.nodes, true))
			after, err := spec.ClusterMetadata("test")
			require.NoError(t, err)
			require.Equal(t, &want, after)
			// detach must not record a pending entry cleanup, the way a
			// scale-in does: the next refresh would delete the discovery entry
			// of the handed-over instance.
			require.Empty(t, after.Topology.PendingGrafanaEntryCleanups)
			backups, err := os.ReadDir(m.specManager.Path("test", spec.BackupDirName))
			require.NoError(t, err)
			require.Len(t, backups, 1)
			backup, err := os.ReadFile(m.specManager.Path("test", spec.BackupDirName, backups[0].Name()))
			require.NoError(t, err)
			require.Equal(t, original, backup)
		})
	}
}

func TestDetachGrafanaRejectsWithoutSaving(t *testing.T) {
	for _, tc := range []struct {
		name   string
		nodes  []string
		locked bool
		other  string
		want   string
	}{
		{name: "no nodes", want: "at least one"},
		{name: "empty ID", nodes: []string{"n1:3000", " "}, want: "must not be empty"},
		{name: "unknown ID", nodes: []string{"n1:3000", "missing:3000"}, want: "does not exist"},
		{name: "mixed roles", nodes: []string{"n1:3000", "n1:2379"}, want: "not Grafana"},
		{name: "stage1", nodes: []string{"n1:3000"}, locked: true, want: "scale-out"},
		{name: "unreadable other metadata", nodes: []string{"n1:3000"}, other: "topology: [", want: "cluster \"other\""},
		{name: "missing other topology", nodes: []string{"n1:3000"}, other: "user: tidb\n", want: "has no topology"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newGrafanaDetachTestManager(t)
			require.NoError(t, spec.SaveClusterMeta("test", grafanaDetachTestMetadata(t)))
			if tc.locked {
				require.NoError(t, os.WriteFile(m.specManager.Path("test", spec.ScaleOutLockName), []byte("{}"), 0o600))
			}
			if tc.other != "" {
				require.NoError(t, os.MkdirAll(m.specManager.Path("other"), 0o700))
				require.NoError(t, os.WriteFile(m.specManager.Path("other", "meta.yaml"), []byte(tc.other), 0o600))
			}
			before, err := os.ReadFile(m.specManager.Path("test", "meta.yaml"))
			require.NoError(t, err)
			require.ErrorContains(t, m.DetachGrafana("test", tc.nodes, true), tc.want)
			after, err := os.ReadFile(m.specManager.Path("test", "meta.yaml"))
			require.NoError(t, err)
			require.Equal(t, before, after)
			backups, err := os.ReadDir(m.specManager.Path("test", spec.BackupDirName))
			require.NoError(t, err)
			require.Empty(t, backups)
		})
	}
}

func TestDetachGrafanaDirectorySafety(t *testing.T) {
	for _, tc := range []struct {
		name   string
		nodes  []string // detach targets, defaults to n1:3000
		modify func(*spec.ClusterMeta)
		other  bool
		want   string // expected in the error that stops the detach
		warn   string // expected in the warning about settings the check could not place
		secret string // set in the topology, and expected in neither the output nor the error
	}{
		{name: "default shared host and sibling directories"},
		{name: "Grafana nested in PD", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].DeployDir = "/home/tidb/deploy/pd-2379/grafana-3000"
		}, want: "overlaps"},
		{name: "managed directory nested in Grafana", modify: func(m *spec.ClusterMeta) {
			m.Topology.TiDBServers[0].DeployDir = "/home/tidb/deploy/grafana-3000/tidb"
		}, want: "overlaps"},
		{name: "managed external log", modify: func(m *spec.ClusterMeta) {
			m.Topology.TiDBServers[0].LogDir = "/home/tidb/deploy/grafana-3000/tidb-logs"
		}, want: "overlaps"},
		{name: "multi data directories", modify: func(m *spec.ClusterMeta) {
			m.Topology.TiKVServers[0].DataDir = "/var/lib/tikv,/home/tidb/deploy/grafana-3000/kv-data"
		}, want: "overlaps"},
		{name: "listed log directory", modify: func(m *spec.ClusterMeta) {
			// clean takes the log directory as a list: its second entry lies
			// inside the Grafana to be detached.
			m.Topology.TiDBServers[0].LogDir = "/home/tidb/log/tidb-4000,/home/tidb/deploy/grafana-3000/tidb-log"
		}, want: `overlaps cluster "test" node n1:4000 log "/home/tidb/deploy/grafana-3000/tidb-log"`},
		{name: "listed log directory that is relative is refused", modify: func(m *spec.ClusterMeta) {
			// Each listed directory must be an absolute literal, as any path
			// TiUP records must.
			m.Topology.TiDBServers[0].LogDir = "/home/tidb/log/tidb-4000,../tidb-log"
		}, want: "absolute literal path"},
		{name: "gap in a retained data list is refused", modify: func(m *spec.ClusterMeta) {
			// clean does not skip the empty element: it removes "*" relative
			// to the remote login home, where a detached Grafana may live.
			m.Topology.TiKVServers[0].DataDir = "/var/lib/tikv,"
		}, want: `data directory "/var/lib/tikv,": an empty element in the list`},
		{name: "gap in a retained log list is refused", modify: func(m *spec.ClusterMeta) {
			m.Topology.PDServers[0].LogDir = "/home/tidb/log/pd-2379,"
		}, want: "an empty element in the list"},
		{name: "detached Grafana at a path with a comma is taken as recorded", modify: func(m *spec.ClusterMeta) {
			// Its directories are one path each: no operation splits them.
			m.Topology.Grafanas[0].DeployDir = "/srv/grafana,blue"
		}},
		{name: "monitored directory", modify: func(m *spec.ClusterMeta) {
			m.Topology.MonitoredOptions.DeployDir = "/home/tidb/deploy/grafana-3000/monitor"
		}, want: "monitored deploy"},
		{name: "relative monitored data after edit-config", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].DeployDir = "/home/tidb/data/monitor-9100/grafana-3000"
			m.Topology.MonitoredOptions.DataDir = "data/monitor-9100"
		}, want: "absolute literal path"},
		{name: "relative instance deploy dir after edit-config", modify: func(m *spec.ClusterMeta) {
			// A relative recorded path resolves against the remote login
			// home, which the metadata does not record: it can be /root for
			// root or any custom home for a pre-existing account. What TiUP
			// records itself must be set straight; it is not warned about.
			m.Topology.TiDBServers[0].DeployDir = "tidb-deploy-4000"
		}, want: "absolute literal path"},
		{name: "TiFlash external cache", modify: func(m *spec.ClusterMeta) {
			m.Topology.TiFlashServers[0].ManageHost = "n1"
			m.Topology.TiFlashServers[0].Config = map[string]any{spec.TiFlashRemoteCacheDir: "/home/tidb/deploy/grafana-3000/cache"}
		}, want: spec.TiFlashRemoteCacheDir},
		{name: "global Grafana external data", modify: func(m *spec.ClusterMeta) {
			m.Topology.ServerConfigs.Grafana = map[string]string{"paths.data": "/home/tidb/deploy/pd-2379/shared"}
		}, want: "paths.data"},
		{name: "instance path overrides global", modify: func(m *spec.ClusterMeta) {
			m.Topology.ServerConfigs.Grafana = map[string]string{"paths.data": "/home/tidb/deploy/pd-2379/shared"}
			m.Topology.Grafanas[0].Config["paths.data"] = "/srv/independent-grafana-data"
		}},
		{name: "relative override", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["paths.data"] = "data"
		}, warn: `paths.data = "data"`},
		{name: "override with a character no plain path has", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["paths.data"] = "/srv/grafana:data"
		}, warn: `paths.data = "/srv/grafana:data"`},
		{name: "managed shell glob", modify: func(m *spec.ClusterMeta) {
			m.Topology.PDServers[0].DeployDir = "/srv/pd*"
			m.Topology.Grafanas[0].DeployDir = "/srv/pd-grafana"
		}, want: "whitespace or shell metacharacters"},
		{name: "managed shell whitespace", modify: func(m *spec.ClusterMeta) {
			m.Topology.PDServers[0].DeployDir = "/srv/pd /srv/grafana"
			m.Topology.Grafanas[0].DeployDir = "/srv/grafana"
		}, want: "whitespace or shell metacharacters"},
		{name: "shell syntax hidden by path cleaning", modify: func(m *spec.ClusterMeta) {
			m.Topology.TiDBServers[0].LogDir = "/home/tidb/deploy/grafana-3000 /../tidb-4000-log"
		}, want: "whitespace or shell metacharacters"},
		{name: "mixed ignore_exporter keeps monitored check", modify: func(m *spec.ClusterMeta) {
			// A host sharing only its manage_host with non-ignoring
			// instances can ignore exporters without failing topology
			// validation, but DestroyMonitored still cleans the shared
			// manage host when the last non-ignoring instance goes away.
			m.Topology.MonitoredOptions.DeployDir = "/home/tidb/deploy/grafana-3000/monitor"
			m.Topology.TiKVServers[0].Host = "n5"
			m.Topology.TiKVServers[0].ManageHost = "n1"
			m.Topology.TiKVServers[0].IgnoreExporter = true
		}, want: "monitored deploy"},
		{name: "root SSH home monitored data divergence", modify: func(m *spec.ClusterMeta) {
			// spec.Abs maps relative paths under /home/<user>, but a root
			// SSH session starts in /root, so cleanup removes /root/data/...
			// while the check without the SSH-home entry would only cover
			// /home/root/data/...
			m.User = "root"
			m.Topology.GlobalOptions.User = "root"
			m.Topology.Grafanas[0].DeployDir = "/root/data/monitor-9100/grafana-3000"
			m.Topology.MonitoredOptions.DataDir = "data/monitor-9100"
		}, want: "absolute literal path"},
		{name: "root SSH home instance dir divergence", modify: func(m *spec.ClusterMeta) {
			m.User = "root"
			m.Topology.GlobalOptions.User = "root"
			m.Topology.TiDBServers[0].DeployDir = "tidb-deploy-4000"
			m.Topology.Grafanas[0].DeployDir = "/root/tidb-deploy-4000/grafana-3000"
		}, want: "absolute literal path"},
		{name: "empty override", modify: func(m *spec.ClusterMeta) {
			// Empty leaves Grafana's default, which lies below the deploy
			// directory.
			m.Topology.Grafanas[0].Config["paths.logs"] = ""
		}},
		{name: "environment provider", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["paths.plugins"] = "/srv/$__env{PLUGIN_DIR}"
		}, warn: `paths.plugins = "/srv/$__env{PLUGIN_DIR}"`},
		{name: "different host does not block", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[1].Config = map[string]string{"paths.data": "$__env{DATA_DIR}"}
		}},
		{name: "setting of another managed Grafana on the host is reported", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[1].ManageHost = "n1"
			m.Topology.Grafanas[1].Config = map[string]string{"paths.data": "$__env{DATA_DIR}"}
		}, warn: `node n2:3001: paths.data = "$__env{DATA_DIR}"`},
		{name: "path prefix is not overlap", modify: func(m *spec.ClusterMeta) {
			m.Topology.TiDBServers[0].DeployDir = "/home/tidb/deploy/grafana-3000-other"
		}},
		{name: "cross cluster parent", other: true, modify: func(m *spec.ClusterMeta) {
			m.Topology.PDServers[0].DeployDir = "/home/tidb/deploy"
		}, want: `cluster "other"`},
		{name: "IPv6 compressed and expanded spellings", nodes: []string{"[2001:db8::1]:3000"}, modify: func(m *spec.ClusterMeta) {
			// One machine recorded as a compressed literal on Grafana and as
			// an expanded literal on PD: comparing recorded strings would
			// put the two in different host groups and miss the overlap.
			m.Topology.Grafanas[0].Host = "2001:db8::1"
			m.Topology.Grafanas[0].DeployDir = "/home/tidb/deploy/pd-2379/grafana-3000"
			m.Topology.PDServers[0].Host = "2001:0db8:0000:0000:0000:0000:0000:0001"
		}, want: "overlaps"},
		{name: "IPv4-mapped spelling matches IPv4", nodes: []string{"[::ffff:192.168.1.1]:3000"}, modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Host = "::ffff:192.168.1.1"
			m.Topology.Grafanas[0].DeployDir = "/home/tidb/deploy/pd-2379/grafana-3000"
			m.Topology.PDServers[0].Host = "192.168.1.1"
		}, want: "overlaps"},
		{name: "Grafana database file inside PD data", modify: func(m *spec.ClusterMeta) {
			m.Topology.PDServers[0].DataDir = "/home/tidb/data/pd-2379"
			m.Topology.Grafanas[0].Config["database.url"] = "/home/tidb/data/pd-2379/grafana.db"
		}, want: "database.url"},
		{name: "database path in managed directory", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["database.path"] = "/home/tidb/deploy/pd-2379/grafana.db"
		}, want: "database.path"},
		{name: "quoted database path is read without the quotes", modify: func(m *spec.ClusterMeta) {
			// TiUP writes the quotes into grafana.ini, and the INI library
			// Grafana reads the file with takes them off again.
			m.Topology.Grafanas[0].Config["database.path"] = `"/home/tidb/deploy/pd-2379/grafana.db"`
		}, want: `database.path "/home/tidb/deploy/pd-2379/grafana.db" overlaps`},
		{name: "global database url", modify: func(m *spec.ClusterMeta) {
			m.Topology.PDServers[0].DataDir = "/home/tidb/data/pd-2379"
			m.Topology.ServerConfigs.Grafana = map[string]string{"database.url": "/home/tidb/data/pd-2379/grafana.db"}
		}, want: "database.url"},
		{name: "external database url does not block", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["database.url"] = "mysql://user:secret@db.example.com:3306/grafana"
		}},
		{name: "SQLite database url is reported", modify: func(m *spec.ClusterMeta) {
			// A URL with its own syntax, which TiUP does not follow.
			m.Topology.PDServers[0].DataDir = "/home/tidb/data/pd-2379"
			m.Topology.Grafanas[0].Config["database.url"] = "sqlite:///home/tidb/data/pd-2379/grafana.db"
		}, warn: "database.url = (value not shown, as it may hold credentials)"},
		{name: "SQLite database url in upper case is reported", modify: func(m *spec.ClusterMeta) {
			// Grafana parses the URL, which does not distinguish SQLITE3 from
			// sqlite3: a local database, here inside the PD data directory.
			m.Topology.PDServers[0].DataDir = "/home/tidb/data/pd-2379"
			m.Topology.Grafanas[0].Config["database.url"] = "SQLITE3:///home/tidb/data/pd-2379/grafana.db"
		}, warn: "database.url = (value not shown"},
		{name: "relative database path stays covered", modify: func(m *spec.ClusterMeta) {
			// Resolves below paths.data (or the working directory), both of
			// which the deploy or paths.data entries already cover.
			m.Topology.Grafanas[0].Config["database.path"] = "grafana.db"
		}},
		{name: "dot-dot database path is reported", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["database.path"] = "../../etc/grafana/grafana.db"
		}, warn: `database.path = "../../etc/grafana/grafana.db"`},
		{name: "net-climbing database path is reported", modify: func(m *spec.ClusterMeta) {
			// The first dot-dot cancels against "data"; the second one
			// still climbs above the base, so the location is unknown.
			m.Topology.Grafanas[0].Config["database.path"] = "data/../../pd-data/grafana.db"
		}, warn: `database.path = "data/../../pd-data/grafana.db"`},
		{name: "cancelling dot-dot database path stays covered", modify: func(m *spec.ClusterMeta) {
			// "data/.." resolves back to the base itself, so the file stays
			// inside the protected data directory.
			m.Topology.Grafanas[0].Config["database.path"] = "data/../grafana.db"
		}},
		{name: "database path with a percent escape is reported", modify: func(m *spec.ClusterMeta) {
			// Grafana hands the path to SQLite in a file: URI, where %2D
			// reads as "-", into the directory of a managed PD here.
			m.Topology.Grafanas[0].Config["database.path"] = "/home/tidb/deploy/pd%2D2379/grafana.db"
		}, warn: `database.path = "/home/tidb/deploy/pd%2D2379/grafana.db"`},
		{name: "database path from the environment is reported", modify: func(m *spec.ClusterMeta) {
			// Grafana expands the expression before using the path, so the
			// file can be anywhere.
			m.Topology.Grafanas[0].Config["database.path"] = "$__env{GRAFANA_DB}"
		}, warn: `database.path = "$__env{GRAFANA_DB}"`},
		{name: "paths.data ending in a backslash is reported", modify: func(m *spec.ClusterMeta) {
			// grafana.ini continues the value with the next line, so the path
			// read here is not the one Grafana gets.
			m.Topology.Grafanas[0].Config["paths.data"] = "/srv/grafana-data\\"
		}, warn: `paths.data = "/srv/grafana-data\\"`},
		{name: "database path ending in a backslash is reported", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["database.path"] = "/srv/grafana.db\\"
		}, warn: `database.path = "/srv/grafana.db\\"`},
		{name: "database path with a space is reported", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["database.path"] = "/srv/grafana data/grafana.db"
		}, warn: `database.path = "/srv/grafana data/grafana.db"`},
		{name: "connection string inside PD data", modify: func(m *spec.ClusterMeta) {
			// Grafana hands a connection string to the database driver as it
			// is, so a plain path is all TiUP can read in it.
			m.Topology.PDServers[0].DataDir = "/home/tidb/data/pd-2379"
			m.Topology.Grafanas[0].Config["database.connection_string"] = "/home/tidb/data/pd-2379/grafana.db"
		}, want: "database.connection_string"},
		{name: "connection string in its own syntax is reported", modify: func(m *spec.ClusterMeta) {
			m.Topology.PDServers[0].DataDir = "/home/tidb/data/pd-2379"
			m.Topology.Grafanas[0].Config["database.connection_string"] = "file:/home/tidb/data/pd-2379/grafana.db?cache=shared&mode=rwc"
		}, warn: "database.connection_string = (value not shown, as it may hold credentials)"},

		{name: "connection string naming a host in its URI is reported", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["database.connection_string"] = "file://db.example.com/srv/grafana.db"
		}, warn: "database.connection_string = (value not shown, as it may hold credentials)"},
		{name: "connection string with credentials is reported without its value", modify: func(m *spec.ClusterMeta) {
			// The driver's own syntax: TiUP reads no path in it, and prints none
			// of it either.
			m.Topology.Grafanas[0].Config["database.connection_string"] = "grafana:s3cret@tcp(db.example.com:3306)/grafana"
		}, warn: "database.connection_string = (value not shown, as it may hold credentials)", secret: "s3cret"},
		{name: "database url with credentials is reported without its value", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["database.url"] = "sqlite3://grafana:s3cret@db.example.com/grafana.db"
		}, warn: "database.url = (value not shown, as it may hold credentials)", secret: "s3cret"},
		{name: "any absolute setting is protected", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["log.file.file"] = "/home/tidb/deploy/pd-2379/grafana.log"
		}, want: "log.file.file"},
		{name: "quoted setting is protected", modify: func(m *spec.ClusterMeta) {
			m.Topology.ServerConfigs.Grafana = map[string]string{"security.cert_file": `"/home/tidb/data/pd-2379/server.crt"`}
			m.Topology.PDServers[0].DataDir = "/home/tidb/data/pd-2379"
		}, want: "security.cert_file (value not shown, as it may hold credentials) overlaps"},
		{name: "setting in single quotes is protected", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["log.file.file"] = "'/home/tidb/deploy/pd-2379/grafana.log'"
		}, want: "log.file.file"},
		{name: "password-shaped value in another setting is refused without its value", modify: func(m *spec.ClusterMeta) {
			// Followed as a path, since any absolute value of another setting
			// is; printed it is not.
			m.Topology.Grafanas[0].Config["security.admin_password"] = "/home/tidb/deploy/pd-2379/s3cret"
		}, want: `security.admin_password (value not shown, as it may hold credentials) overlaps cluster "test" node n1:2379 deploy "/home/tidb/deploy/pd-2379"`, secret: "s3cret"},
		{name: "password-shaped value of another managed Grafana is refused without its value", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[1].ManageHost = "n1"
			m.Topology.Grafanas[1].Config = map[string]string{"auth.generic_oauth.client_secret": "/home/tidb/deploy/grafana-3000/s3cret"}
		}, want: `deploy "/home/tidb/deploy/grafana-3000" overlaps cluster "test" node n2:3001 auth.generic_oauth.client_secret (value not shown, as it may hold credentials)`, secret: "s3cret"},
		{name: "global setting is protected", modify: func(m *spec.ClusterMeta) {
			m.Topology.ServerConfigs.Grafana = map[string]string{"security.cert_file": "/home/tidb/data/pd-2379/server.crt"}
			m.Topology.PDServers[0].DataDir = "/home/tidb/data/pd-2379"
		}, want: "security.cert_file"},
		{name: "instance setting overrides the global one", modify: func(m *spec.ClusterMeta) {
			m.Topology.ServerConfigs.Grafana = map[string]string{"security.cert_file": "/home/tidb/data/pd-2379/server.crt"}
			m.Topology.Grafanas[0].Config["security.cert_file"] = "/srv/certs/server.crt"
		}},
		{name: "absolute setting is protected as written", modify: func(m *spec.ClusterMeta) {
			// No shell of TiUP's is handed a protected path, so its characters
			// are not held against it.
			m.Topology.Grafanas[0].Config["dashboards.json.path"] = "/srv/my dashboards"
		}},
		{name: "setting at the root does not block", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["auth.signout_redirect_url"] = "/"
		}},
		{name: "quoted relative setting does not block", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["dashboards.json.path"] = `"dashboards"`
		}},
		{name: "relative setting that escapes is not followed", modify: func(m *spec.ClusterMeta) {
			// Only paths.* and the database location are reported; in any other
			// setting a value like this is more likely a secret than a place.
			m.Topology.Grafanas[0].Config["dashboards.json.path"] = "../../dashboards"
		}},
		{name: "setting ending in a backslash is not followed", modify: func(m *spec.ClusterMeta) {
			// grafana.ini continues it with the next line of the file, so the
			// value read here is not what Grafana gets. Were it followed, it
			// would overlap the PD deploy directory.
			m.Topology.Grafanas[0].Config["dashboards.json.path"] = "/home/tidb/deploy/pd-2379\\"
		}},
		{name: "value like a secret in another setting is not reported", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["security.admin_password"] = `..s3cret\`
		}, secret: "s3cret"},
		{name: "filter ending in a backslash in another setting is not reported", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["auth.ldap.search_filter"] = `(sAMAccountName=%s)\`
		}},
		{name: "relative setting stays covered", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["dashboards.json.path"] = "dashboards"
		}},
		{name: "empty setting is skipped", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["log.file.file"] = ""
		}},
		{name: "expression in a setting that is not a location does not block", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["database.password"] = "${GRAFANA_DB_PASSWORD}"
		}},
		{name: "expression in a log setting is left alone", modify: func(m *spec.ClusterMeta) {
			// Outside paths.* and the database location, where a value leads
			// is not followed: reporting it would raise an alarm over a
			// setting that is no location at all.
			m.Topology.Grafanas[0].Config["log.file.file"] = "$__env{GRAFANA_LOG}"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newGrafanaDetachTestManager(t)
			var output bytes.Buffer
			m.logger.SetStderr(&output)
			metadata := grafanaDetachTestMetadata(t)
			if tc.other {
				other := grafanaDetachTestMetadata(t)
				tc.modify(other)
				require.NoError(t, spec.SaveClusterMeta("other", other))
			} else if tc.modify != nil {
				tc.modify(metadata)
			}
			require.NoError(t, spec.SaveClusterMeta("test", metadata))
			before, err := os.ReadFile(m.specManager.Path("test", "meta.yaml"))
			require.NoError(t, err)
			nodes := tc.nodes
			if len(nodes) == 0 {
				nodes = []string{"n1:3000"}
			}
			err = m.DetachGrafana("test", nodes, true)
			if tc.secret != "" && err != nil {
				require.NotContains(t, err.Error(), tc.secret)
			}
			if tc.secret != "" {
				require.NotContains(t, output.String(), tc.secret)
			}
			if tc.want == "" {
				require.NoError(t, err)
				if tc.warn == "" {
					require.NotContains(t, output.String(), "cannot tell where")
				} else {
					require.Contains(t, output.String(), tc.warn)
				}
				return
			}
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, output.String(), "cannot tell where")
			after, err := os.ReadFile(m.specManager.Path("test", "meta.yaml"))
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

// TestDetachGrafanaWarnsAboutUntoldSettings follows a detach that goes ahead
// although the directory check could not place three settings: the warning
// lists each of them before the confirmation, without the value of the one
// that holds credentials, and the metadata is saved.
func TestDetachGrafanaWarnsAboutUntoldSettings(t *testing.T) {
	m := newGrafanaDetachTestManager(t)
	var output bytes.Buffer
	m.logger.SetStderr(&output)
	metadata := grafanaDetachTestMetadata(t)
	metadata.Topology.Grafanas[0].Config["database.path"] = "/home/tidb/deploy/pd%2D2379/grafana.db"
	metadata.Topology.Grafanas[0].Config["database.connection_string"] = "grafana:s3cret@tcp(db.example.com:3306)/grafana"
	// Neither reported nor printed: a setting that holds no location.
	metadata.Topology.Grafanas[0].Config["security.admin_password"] = `..s3cret\`
	metadata.Topology.Grafanas[1].ManageHost = "n1"
	metadata.Topology.Grafanas[1].Config = map[string]string{"paths.data": "$__env{DATA_DIR}"}
	require.NoError(t, spec.SaveClusterMeta("test", metadata))

	require.NoError(t, m.DetachGrafana("test", []string{"n1:3000"}, true))

	warning := output.String()
	head := "TiUP cannot tell where 3 Grafana setting(s) keep files, and has not checked them:"
	require.Contains(t, warning, head)
	require.Contains(t, warning, `cluster "test" node n1:3000: database.path = "/home/tidb/deploy/pd%2D2379/grafana.db" (it is not a plain path)`)
	require.Contains(t, warning, `cluster "test" node n2:3001: paths.data = "$__env{DATA_DIR}" (it is not a plain absolute path)`)
	require.Contains(t, warning, `cluster "test" node n1:3000: database.connection_string = (value not shown, as it may hold credentials) (it is not a plain path)`)
	require.Contains(t, warning, "If one of them names a place inside a directory TiUP manages, a later scale-in, destroy or clean of this profile deletes or overwrites it.")
	require.NotContains(t, warning, "s3cret")
	require.NotContains(t, warning, "admin_password")
	// It comes with what else the operator is asked to weigh, ahead of the question.
	require.Greater(t, strings.Index(warning, head), strings.Index(warning, "There is no supported reattach command."))
	after, err := spec.ClusterMetadata("test")
	require.NoError(t, err)
	require.Len(t, after.Topology.Grafanas, 1)
}

func TestGrafanaDetachPathsOverlap(t *testing.T) {
	for _, tc := range []struct {
		first, second string
		overlap       bool
	}{
		{"/srv/a", "/srv/a", true},
		{"/srv/a", "/srv/a/data", true},
		{"/srv/a/data", "/srv/a", true},
		{"/srv/a", "/srv/ab", false},
		{"/srv/a/../b", "/srv/b/data", true},
		{"/", "/srv/a", true},
	} {
		require.Equal(t, tc.overlap, grafanaDetachPathsOverlap(tc.first, tc.second), "%s, %s", tc.first, tc.second)
	}
}

func TestDetachGrafanaMissingTopology(t *testing.T) {
	m := newGrafanaDetachTestManager(t)
	require.NoError(t, os.MkdirAll(m.specManager.Path("test"), 0o700))
	path := filepath.Join(m.specManager.Path("test"), "meta.yaml")
	require.NoError(t, os.WriteFile(path, []byte("user: tidb\ntopology: null\n"), 0o600))
	require.ErrorContains(t, m.DetachGrafana("test", []string{"n1:3000"}, true), "has no topology")
}

// TestDetachGrafanaExporterWarningByAddress checks the warning about a host
// that stops being monitored: hosts are recognised by address, as the
// directory check recognises them, so two spellings of one machine do not
// pass for two.
func TestDetachGrafanaExporterWarningByAddress(t *testing.T) {
	for _, test := range []struct {
		name     string
		grafana  string // host of the Grafana to detach
		tikv     string // host of a TiKV that stays, on the same machine
		nodes    []string
		orphaned bool
	}{
		{name: "two spellings of one IPv6 machine are one host", grafana: "2001:db8::1", tikv: "2001:db8:0:0:0:0:0:1", nodes: []string{"[2001:db8::1]:3000"}},
		{name: "a host left without a managed component is reported", grafana: "192.0.2.9", tikv: "192.0.2.1", nodes: []string{"192.0.2.9:3000"}, orphaned: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newGrafanaDetachTestManager(t)
			var output bytes.Buffer
			m.logger.SetStderr(&output)
			m.logger.SetStdout(&output)
			metadata := grafanaDetachTestMetadata(t)
			metadata.Topology.Grafanas[0].Host = test.grafana
			metadata.Topology.TiKVServers[0].Host = test.tikv
			require.NoError(t, spec.SaveClusterMeta("test", metadata))

			require.NoError(t, m.DetachGrafana("test", test.nodes, true))

			warned := strings.Contains(output.String(), "will stop managing and monitoring host")
			require.Equal(t, test.orphaned, warned, "output: %s", output.String())
		})
	}
}

// TestGrafanaDetachFollowUpWarning checks what the handoff says about the
// discovery entry: that refreshes leave it alone, unless a cleanup an earlier
// scale-in could not finish is still pending.
func TestGrafanaDetachFollowUpWarning(t *testing.T) {
	topology := &spec.Specification{}
	require.Contains(t, grafanaDetachFollowUpWarning(topology), "do not check, rewrite or recreate it")
	require.NotContains(t, grafanaDetachFollowUpWarning(topology), "retries")

	topology.PendingGrafanaEntryCleanups = []*spec.GrafanaEntryCleanup{{Host: "removed", Port: 3000, DeployDir: "/srv/grafana-3000"}}
	warning := grafanaDetachFollowUpWarning(topology)
	require.Contains(t, warning, "the next topology refresh retries")
	require.Contains(t, warning, "do not check, rewrite or recreate")
}
