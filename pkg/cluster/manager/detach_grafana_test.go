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
	"os"
	"path/filepath"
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
		want   string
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
			// root or any custom home for a pre-existing account.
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
		}, want: "absolute literal path"},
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
			m.Topology.Grafanas[0].Config["paths.logs"] = ""
		}, want: "absolute literal path"},
		{name: "environment provider", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["paths.plugins"] = "/srv/$__env{PLUGIN_DIR}"
		}, want: "whitespace or shell metacharacters"},
		{name: "different host does not block", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[1].Config = map[string]string{"paths.data": "$__env{DATA_DIR}"}
		}},
		{name: "same manage host validates other Grafana paths", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[1].ManageHost = "n1"
			m.Topology.Grafanas[1].Config = map[string]string{"paths.data": "$__env{DATA_DIR}"}
		}, want: "absolute literal path"},
		{name: "path prefix is not overlap", modify: func(m *spec.ClusterMeta) {
			m.Topology.TiDBServers[0].DeployDir = "/home/tidb/deploy/grafana-3000-other"
		}},
		{name: "cross cluster parent", other: true, modify: func(m *spec.ClusterMeta) {
			m.Topology.PDServers[0].DeployDir = "/home/tidb/deploy"
		}, want: "cluster \"other\""},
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
		{name: "sqlite-prefixed database url", modify: func(m *spec.ClusterMeta) {
			m.Topology.PDServers[0].DataDir = "/home/tidb/data/pd-2379"
			m.Topology.Grafanas[0].Config["database.url"] = "sqlite:///home/tidb/data/pd-2379/grafana.db"
		}, want: "database.url"},
		{name: "database path in managed directory", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["database.path"] = "/home/tidb/deploy/pd-2379/grafana.db"
		}, want: "database.path"},
		{name: "global database url", modify: func(m *spec.ClusterMeta) {
			m.Topology.PDServers[0].DataDir = "/home/tidb/data/pd-2379"
			m.Topology.ServerConfigs.Grafana = map[string]string{"database.url": "/home/tidb/data/pd-2379/grafana.db"}
		}, want: "database.url"},
		{name: "external database url does not block", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["database.url"] = "mysql://user:secret@db.example.com:3306/grafana"
		}},
		{name: "relative database path stays covered", modify: func(m *spec.ClusterMeta) {
			// Resolves inside paths.data (or the working directory), both of
			// which the deploy or paths.data entries already cover.
			m.Topology.Grafanas[0].Config["database.path"] = "grafana.db"
		}},
		{name: "dot-dot database path rejected", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["database.path"] = "../../etc/grafana/grafana.db"
		}, want: "can resolve outside"},
		{name: "net-climbing database path rejected", modify: func(m *spec.ClusterMeta) {
			// The first dot-dot cancels against "data"; the second one
			// still climbs above the base, so the location is unknown.
			m.Topology.Grafanas[0].Config["database.path"] = "data/../../pd-data/grafana.db"
		}, want: "can resolve outside"},
		{name: "cancelling dot-dot database path stays covered", modify: func(m *spec.ClusterMeta) {
			// "data/.." resolves back to the base itself, so the file stays
			// inside the protected data directory.
			m.Topology.Grafanas[0].Config["database.path"] = "data/../grafana.db"
		}},
		{name: "database path from the environment rejected", modify: func(m *spec.ClusterMeta) {
			// Grafana expands the expression before using the path, so the
			// file can be anywhere.
			m.Topology.Grafanas[0].Config["database.path"] = "$__env{GRAFANA_DB}"
		}, want: "configuration expression"},
		{name: "database path with an expression inside rejected", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["database.path"] = "/srv/$__env{DB_DIR}/grafana.db"
		}, want: "configuration expression"},
		{name: "database url with parameters", modify: func(m *spec.ClusterMeta) {
			// The parameters only tune the connection, and never reach a
			// shell of TiUP's.
			m.Topology.PDServers[0].DataDir = "/home/tidb/data/pd-2379"
			m.Topology.Grafanas[0].Config["database.url"] = "sqlite3:///home/tidb/data/pd-2379/grafana.db?cache=private&mode=rwc&_journal_mode=WAL"
		}, want: "database.url"},
		{name: "database url with parameters does not block elsewhere", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["database.url"] = "sqlite3:///srv/grafana/grafana.db?cache=private&mode=rwc&_journal_mode=WAL"
		}},
		{name: "connection string inside PD data", modify: func(m *spec.ClusterMeta) {
			// Grafana hands a connection string to the database driver as it
			// is, so it alone decides where the database file is.
			m.Topology.PDServers[0].DataDir = "/home/tidb/data/pd-2379"
			m.Topology.Grafanas[0].Config["database.connection_string"] = "/home/tidb/data/pd-2379/grafana.db"
		}, want: "database.connection_string"},
		{name: "connection string as file URI inside PD data", modify: func(m *spec.ClusterMeta) {
			m.Topology.PDServers[0].DataDir = "/home/tidb/data/pd-2379"
			m.Topology.Grafanas[0].Config["database.connection_string"] = "file:/home/tidb/data/pd-2379/grafana.db?cache=shared&mode=rwc"
		}, want: "database.connection_string"},
		{name: "connection string relative to the working directory does not block", modify: func(m *spec.ClusterMeta) {
			// The form that turns on write-ahead logging in Grafana 7.x.
			m.Topology.Grafanas[0].Config["database.connection_string"] = "file:data/grafana.db?cache=private&mode=rwc&_journal_mode=WAL"
		}},
		{name: "connection string of an external database does not block", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["database.connection_string"] = "grafana:secret@tcp(db.example.com:3306)/grafana"
		}},
		{name: "connection string of an in-memory database does not block", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["database.connection_string"] = "file::memory:?cache=shared"
		}},
		{name: "connection string from the environment rejected", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["database.connection_string"] = "$__env{GRAFANA_CONNECTION}"
		}, want: "configuration expression"},
		{name: "connection string with an encoded path rejected", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["database.connection_string"] = "file:/srv/pd%2Ddata/grafana.db"
		}, want: "file: URI"},
		{name: "connection string naming an authority rejected", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["database.connection_string"] = "file://localhost/srv/grafana.db"
		}, want: "file: URI"},
		{name: "any absolute setting is protected", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["log.file.file"] = "/home/tidb/deploy/pd-2379/grafana.log"
		}, want: "log.file.file"},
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
		{name: "setting escaping Grafana's directories rejected", modify: func(m *spec.ClusterMeta) {
			m.Topology.Grafanas[0].Config["dashboards.json.path"] = "../../dashboards"
		}, want: "can resolve outside"},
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
			// is not followed: rejecting it would block detach over a setting
			// that is no location at all.
			m.Topology.Grafanas[0].Config["log.file.file"] = "$__env{GRAFANA_LOG}"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newGrafanaDetachTestManager(t)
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
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
			after, err := os.ReadFile(m.specManager.Path("test", "meta.yaml"))
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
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
