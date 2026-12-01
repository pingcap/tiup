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
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pingcap/tiup/pkg/cluster/ctxt"
	operator "github.com/pingcap/tiup/pkg/cluster/operation"
	"github.com/pingcap/tiup/pkg/cluster/spec"
	logprinter "github.com/pingcap/tiup/pkg/logger/printer"
	"github.com/pingcap/tiup/pkg/set"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// lifecycleCaptureExecutor records what a lifecycle operation would run on a
// host instead of running it. Empty ss output models stopped ports.
type lifecycleCaptureExecutor struct {
	commands []string
}

func (e *lifecycleCaptureExecutor) Execute(_ context.Context, cmd string, _ bool, _ ...time.Duration) ([]byte, []byte, error) {
	e.commands = append(e.commands, cmd)
	return nil, nil, nil
}

func (*lifecycleCaptureExecutor) Transfer(_ context.Context, _, _ string, _ bool, _ int, _ bool) error {
	return nil
}

// grafanaDetachLifecycleMetadata is a cluster with a Grafana on each of two
// hosts, and on the first one an instance of every kind whose cleanup is not
// just its own three directories: a second data directory, a remote cache, a
// data directory below the deploy directory, and a log directory recorded as a
// list.
func grafanaDetachLifecycleMetadata(t *testing.T, tls bool) *spec.ClusterMeta {
	t.Helper()
	metadata := &spec.ClusterMeta{User: "tidb", Version: "v8.5.6", Topology: &spec.Specification{}}
	require.NoError(t, yaml.Unmarshal([]byte(fmt.Sprintf(`
global:
  user: tidb
  deploy_dir: /tidb-deploy
  data_dir: /tidb-data
  log_dir: /tidb-log
  enable_tls: %t
component_versions:
  grafana: v8.5.6
monitored:
  deploy_dir: /tidb-deploy/monitor-9100
  data_dir: /tidb-data/monitor-9100
  log_dir: /tidb-log/monitor-9100
pd_servers:
  - host: n1
  - host: n2
tidb_servers:
  - host: n1
    # clean takes a log directory as a list split at commas, where the other
    # operations take it as one path.
    log_dir: /tidb-log/tidb-4000,/ssd/tidb-log
tikv_servers:
  - host: n1
    # The second one has ".service" in its name: it is a directory to check,
    # not a unit file.
    data_dir: /tidb-data/tikv-20160,/ssd/tikv.service-data
tiflash_servers:
  - host: n1
    data_dir: /tidb-data/tiflash-9000
    config:
      storage.remote.cache.dir: /tidb-flash-cache
monitoring_servers:
  - host: n1
    data_dir: /tidb-deploy/prometheus-9090/data
grafana_servers:
  - host: n1
  - host: n2
`, tls)), metadata.Topology))
	spec.ExpandRelativeDir(metadata.Topology)
	return metadata
}

// whatTiUPDeletes runs what removes files on the hosts of a cluster against
// executors that only record, and returns the paths removed on each one.
func whatTiUPDeletes(t *testing.T, metadata *spec.ClusterMeta) map[string][]string {
	t.Helper()
	hosts := set.NewStringSet()
	metadata.Topology.IterInstance(func(ins spec.Instance) {
		hosts.Insert(ins.GetManageHost())
	})
	logger := logprinter.NewLogger("")
	logger.SetStdout(io.Discard)
	logger.SetStderr(io.Discard)
	executors := map[string]*lifecycleCaptureExecutor{}
	ctx := ctxt.New(context.Background(), len(hosts.Slice()), logger)
	inner := ctxt.GetInner(ctx)
	for _, host := range hosts.Slice() {
		executors[host] = &lifecycleCaptureExecutor{}
		inner.SetExecutor(host, executors[host])
	}
	// Destroy ends by taking the SSH public key off each host.
	inner.PublicKeyPath = filepath.Join(t.TempDir(), "id_rsa.pub")
	require.NoError(t, os.WriteFile(inner.PublicKeyPath, []byte("ssh-ed25519 test-key"), 0600))

	topo := metadata.Topology
	// Destroy removes everything, or less where the data is to be kept; a
	// scale-in removes the same for the instances it takes out.
	require.NoError(t, operator.Destroy(ctx, topo, operator.Options{}))
	require.NoError(t, operator.Destroy(ctx, topo, operator.Options{RetainDataRoles: []string{spec.ComponentPrometheus}}))
	// Clean removes the data and the logs.
	require.NoError(t, operator.CleanupComponent(ctx, getCleanupFiles(topo, true, true, false, true, nil, nil), true))
	// Disabling TLS with the certificates cleaned up removes them.
	require.NoError(t, operator.CleanupComponent(ctx, getCleanupFiles(topo, false, false, true, false, nil, nil), true))

	deleted := make(map[string][]string)
	for host, exec := range executors {
		deleted[host] = removedPaths(exec.commands)
	}
	return deleted
}

// removedPaths lists the paths whose contents the recorded commands remove: a
// pattern stands for what lies below its directory, any other argument for
// itself. The unit files are left out, told by the directory they are written
// to: TiUP names one after the service it starts, and removes it only together
// with the instance that runs that service. A directory that merely has
// ".service" in its name stays in the list.
func removedPaths(commands []string) []string {
	paths := set.NewStringSet()
	for _, cmd := range commands {
		// A command may be wrapped for a shell: bash -c 'rm -rf ...;'
		_, rm, ok := strings.Cut(cmd, "rm -rf ")
		if !ok {
			continue
		}
		for _, path := range strings.Fields(strings.TrimRight(rm, ";'")) {
			if strings.HasPrefix(path, "/etc/systemd/system/") || strings.HasPrefix(path, "~/.config/systemd/user/") {
				continue
			}
			if i := strings.IndexAny(path, "*?["); i >= 0 {
				path = filepath.Dir(path[:i])
			}
			paths.Insert(filepath.Clean(path))
		}
	}
	list := paths.Slice()
	slices.Sort(list)
	return list
}

// TestDetachCheckCoversWhatTiUPDeletes holds the directory check to the code
// that deletes. Every path that the lifecycle operations remove from a host
// must be one the check refuses to hand a Grafana over in: a deletion added
// to them without the check following fails here.
func TestDetachCheckCoversWhatTiUPDeletes(t *testing.T) {
	for _, tls := range []bool{false, true} {
		t.Run(fmt.Sprintf("TLS %v", tls), func(t *testing.T) {
			// What TiUP deletes from the cluster once both Grafana instances
			// are handed over: the operations then run on what is left.
			handedOver := postDetachMeta(grafanaDetachLifecycleMetadata(t, tls), []string{"n1:3000", "n2:3000"})
			deleted := whatTiUPDeletes(t, handedOver)

			// The operations must remove more than an instance's own three
			// directories, or what follows would prove little.
			require.Subset(t, deleted["n1"], []string{
				"/tidb-deploy/pd-2379",
				"/ssd/tikv.service-data",
				"/tidb-flash-cache",
				"/tidb-deploy/monitor-9100",
				"/tidb-data/monitor-9100",
				"/tidb-deploy/prometheus-9090/conf",
				"/ssd/tidb-log",
				"/tidb-log/tidb-4000,/ssd/tidb-log",
				// With TLS on, the destroy that keeps the data removes it;
				// with TLS off, disabling TLS with a cleanup does.
				"/tidb-deploy/prometheus-9090/tls",
			})
			require.Subset(t, deleted["n2"], []string{"/tidb-deploy/pd-2379", "/tidb-deploy/monitor-9100"})

			for _, host := range []string{"n1", "n2"} {
				for _, path := range deleted[host] {
					t.Run(host+" "+path, func(t *testing.T) {
						m := newGrafanaDetachTestManager(t)
						metadata := grafanaDetachLifecycleMetadata(t, tls)
						// The Grafana handed over on the host keeps its files
						// where TiUP deletes. A setting of Grafana's must be a plain
						// path, so a place with a comma in it can only be the
						// directory of the instance itself.
						for i, grafana := range metadata.Topology.Grafanas {
							if grafana.Host != host {
								continue
							}
							if strings.Contains(path, ",") {
								metadata.Topology.Grafanas[i].DeployDir = path
							} else {
								metadata.Topology.Grafanas[i].Config = map[string]string{"paths.data": path}
							}
						}
						require.NoError(t, spec.SaveClusterMeta("test", metadata))

						err := m.DetachGrafana("test", []string{host + ":3000"}, true)
						require.ErrorContains(t, err, "overlaps")
						if strings.Contains(path, ",") {
							// Only the recorded value as a whole is this path. A
							// directory listed in it would do as well, since the
							// directories of the Grafana are split the same way.
							require.ErrorContains(t, err, fmt.Sprintf("log %q", path))
						}
					})
				}
			}
		})
	}
}
