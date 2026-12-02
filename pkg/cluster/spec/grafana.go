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

package spec

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"maps"
	"net"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"text/template"

	"github.com/pingcap/errors"
	"github.com/pingcap/tiup/embed"
	"github.com/pingcap/tiup/pkg/cluster/ctxt"
	"github.com/pingcap/tiup/pkg/cluster/template/config"
	"github.com/pingcap/tiup/pkg/cluster/template/scripts"
	"github.com/pingcap/tiup/pkg/meta"
	"github.com/pingcap/tiup/pkg/utils"
	"gopkg.in/ini.v1"
	"gopkg.in/yaml.v3"
)

// GrafanaSpec represents the Grafana topology specification in topology.yaml
type GrafanaSpec struct {
	Host              string               `yaml:"host"`
	ManageHost        string               `yaml:"manage_host,omitempty" validate:"manage_host:editable"`
	SSHPort           int                  `yaml:"ssh_port,omitempty" validate:"ssh_port:editable"`
	Patched           bool                 `yaml:"patched,omitempty"`
	IgnoreExporter    bool                 `yaml:"ignore_exporter,omitempty"`
	Port              int                  `yaml:"port" default:"3000"`
	DeployDir         string               `yaml:"deploy_dir,omitempty"`
	Config            map[string]string    `yaml:"config,omitempty" validate:"config:ignore"`
	ResourceControl   meta.ResourceControl `yaml:"resource_control,omitempty" validate:"resource_control:editable"`
	Arch              string               `yaml:"arch,omitempty"`
	OS                string               `yaml:"os,omitempty"`
	DashboardDir      string               `yaml:"dashboard_dir,omitempty" validate:"dashboard_dir:editable"`
	Username          string               `yaml:"username,omitempty" default:"admin" validate:"username:editable"`
	Password          string               `yaml:"password,omitempty" default:"admin" validate:"password:editable"`
	AnonymousEnable   bool                 `yaml:"anonymous_enable" default:"false" validate:"anonymous_enable:editable"`
	RootURL           string               `yaml:"root_url" validate:"root_url:editable"`
	Domain            string               `yaml:"domain" validate:"domain:editable"`
	DefaultTheme      string               `yaml:"default_theme,omitempty" validate:"default_theme:editable"`
	OrgName           string               `yaml:"org_name,omitempty" validate:"org_name:editable"`
	OrgRole           string               `yaml:"org_role,omitempty" validate:"org_role:editable"`
	UseVMAsDatasource bool                 `yaml:"use_vm_as_datasource,omitempty" validate:"use_vm_as_datasource:editable"`
}

// mergedConfig returns the settings written to grafana.ini: global
// (server_configs.grafana) overridden by the instance config. global is not
// modified, it is shared by all Grafana instances.
func (s *GrafanaSpec) mergedConfig(global map[string]string) map[string]string {
	config := make(map[string]string, len(global)+len(s.Config))
	maps.Copy(config, global)
	maps.Copy(config, s.Config)
	return config
}

// GrafanaEntryCleanup records the discovery entry TiUP wrote for a managed
// Grafana it removed, and that no topology refresh has committed since.
//
// The discovery entry is /topology/grafana in PD, where TiDB Dashboard reads
// the address of the Grafana of a cluster. While TiUP manages a Grafana, every
// topology refresh writes to it the address and deploy path of one managed
// instance. The rule for the entry is documented in task.updateGrafanaAndOps.
//
// The rule needs the record because, once no Grafana is managed, a refresh
// must leave the entry alone unless it is the leftover of an instance TiUP
// removed, and with the instance gone from the metadata nothing else can tell
// one from the other. The record is therefore kept for exactly as long as the
// cleanup is owed:
//
//   - task.UpdateMeta adds one for every Grafana it removes, before the
//     refresh that follows runs. That refresh moves the entry to a Grafana
//     still managed or deletes it. Should it fail or be interrupted, the
//     entry may stay at the removed instance, and the record is what lets
//     every later refresh tell that leftover from an entry an operator
//     maintains. This holds for a removal that leaves a Grafana managed no
//     less than for the last one.
//   - A refresh drops the records once it has committed
//     (task.UpdateTopology.settleGrafanaEntryCleanups, by
//     ClearGrafanaEntryCleanups), whether it wrote the entry of a Grafana
//     still managed or deleted the leftover.
//
// Between commands, the metadata carries a record only while a cleanup is
// still owed. Should one outlive its entry after all, because the metadata
// could not be rewritten or a refresh was cut off once it had committed, the
// next refresh settles it at the cost of one read of the entry: an entry is
// deleted only if it is the one recorded, address and deploy path and
// nothing more, so one written by somebody else in the meantime is left
// alone, at that address no less than anywhere else, unless it repeats TiUP's
// entry word for word, as Matches says. The record is a note for TiUP alone, not a managed
// instance, and carries nothing beyond the entry it stands for.
type GrafanaEntryCleanup struct {
	Host      string `yaml:"host,omitempty"`
	Port      int    `yaml:"port,omitempty"`
	DeployDir string `yaml:"deploy_dir,omitempty"`
}

// HostKey returns the canonical form under which recorded hosts are
// compared: a host written as an IP literal is compared by address — the
// same IPv6 machine can be spelled compressed or expanded, and an
// IPv4-mapped literal duplicates its IPv4 form — while any other value
// keeps the recorded string, since hostname aliases of one machine stay
// outside what TiUP can resolve locally.
func HostKey(host string) string {
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return host
}

// Matches reports whether a discovery entry with the address and the deploy
// path given was written for the instance this cleanup belongs to, as TiUP
// writes such an entry: the address says where it runs, the deploy path which
// installation.
//
// An entry that repeats TiUP's in both is that entry as far as TiUP can tell.
// The installation is removed with the instance, so it takes a Grafana set up
// at the very same address and path, and an entry written for it by hand with
// the same content, to be mistaken for the leftover. Telling those apart is
// not worth its cost, and is not done: it would take the revision of TiUP's
// own write, which every refresh would have to persist and which is missing
// after an upgrade, with a match by content as the fallback all the same.
//
// What an entry carries besides the address and the deploy path does tell:
// TiUP writes those two and nothing else, so one with a field more was written
// by somebody else (task.grafanaEntryPointsAt looks). A missing record, a
// null left in a damaged metadata, matches nothing.
func (c *GrafanaEntryCleanup) Matches(ip string, port int, deployDir string) bool {
	if c == nil {
		return false
	}
	return HostKey(c.Host) == HostKey(ip) && c.Port == port && c.DeployDir == deployDir
}

// ClearGrafanaEntryCleanups drops the pending entry cleanups from the saved
// topology of a cluster and leaves the rest of its metadata as it is written.
//
// The file is edited as YAML rather than through ClusterMetadata, which decodes
// and validates the topology: scale-in, scale-out, prune and start run on a
// topology that fails validation, so that an operator can repair it, and the
// record of a refresh that has committed is to be dropped on such a cluster as
// well. Nothing is written when the saved topology carries no record.
func ClearGrafanaEntryCleanups(clusterName string) error {
	manager := GetSpecManager()
	metaFile := manager.Path(clusterName, metaFileName)
	data, err := os.ReadFile(metaFile)
	if err != nil {
		return errors.AddStack(err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return errors.AddStack(err)
	}
	if !dropGrafanaEntryCleanups(&document) {
		return nil
	}
	if data, err = yaml.Marshal(&document); err != nil {
		return errors.AddStack(err)
	}
	backupDir := manager.Path(clusterName, BackupDirName)
	if err := utils.MkdirAll(backupDir, 0755); err != nil {
		return errors.AddStack(err)
	}
	return utils.SaveFileWithBackup(metaFile, data, backupDir)
}

// dropGrafanaEntryCleanups removes the entry cleanups from the topology of a
// metadata document, and reports whether it held any.
func dropGrafanaEntryCleanups(document *yaml.Node) bool {
	if document.Kind != yaml.DocumentNode || len(document.Content) != 1 ||
		document.Content[0].Kind != yaml.MappingNode {
		return false
	}
	metadata := document.Content[0]
	for i := 0; i+1 < len(metadata.Content); i += 2 {
		key, topology := metadata.Content[i], metadata.Content[i+1]
		if key.Value != "topology" || topology.Kind != yaml.MappingNode {
			continue
		}
		for j := 0; j+1 < len(topology.Content); j += 2 {
			if topology.Content[j].Value == "pending_grafana_entry_cleanups" {
				topology.Content = append(topology.Content[:j], topology.Content[j+2:]...)
				return true
			}
		}
	}
	return false
}

// Role returns the component role of the instance
func (s *GrafanaSpec) Role() string {
	return ComponentGrafana
}

// SSH returns the host and SSH port of the instance
func (s *GrafanaSpec) SSH() (string, int) {
	host := s.Host
	if s.ManageHost != "" {
		host = s.ManageHost
	}
	return host, s.SSHPort
}

// GetMainPort returns the main port of the instance
func (s *GrafanaSpec) GetMainPort() int {
	return s.Port
}

// GetManageHost returns the manage host of the instance
func (s *GrafanaSpec) GetManageHost() string {
	if s.ManageHost != "" {
		return s.ManageHost
	}
	return s.Host
}

// IgnoreMonitorAgent returns if the node does not have monitor agents available
func (s *GrafanaSpec) IgnoreMonitorAgent() bool {
	return s.IgnoreExporter
}

// GrafanaComponent represents Grafana component.
type GrafanaComponent struct{ Topology }

// Name implements Component interface.
func (c *GrafanaComponent) Name() string {
	return ComponentGrafana
}

// Role implements Component interface.
func (c *GrafanaComponent) Role() string {
	return RoleMonitor
}

// Source implements Component interface.
func (c *GrafanaComponent) Source() string {
	return ComponentGrafana
}

// CalculateVersion implements the Component interface
func (c *GrafanaComponent) CalculateVersion(clusterVersion string) string {
	// always not follow cluster version, use ""(latest) by default
	version := c.Topology.BaseTopo().GrafanaVersion
	if version != nil && *version != "" {
		return *version
	}
	return clusterVersion
}

// SetVersion implements Component interface.
func (c *GrafanaComponent) SetVersion(version string) {
	*c.BaseTopo().GrafanaVersion = version
}

// Instances implements Component interface.
func (c *GrafanaComponent) Instances() []Instance {
	servers := c.BaseTopo().Grafanas
	ins := make([]Instance, 0, len(servers))

	for _, s := range servers {
		ins = append(ins, &GrafanaInstance{
			BaseInstance: BaseInstance{
				InstanceSpec: s,
				Name:         c.Name(),
				Host:         s.Host,
				ManageHost:   s.ManageHost,
				ListenHost:   c.BaseTopo().GlobalOptions.ListenHost,
				Port:         s.Port,
				SSHP:         s.SSHPort,
				NumaNode:     "",
				NumaCores:    "",

				Ports: []int{
					s.Port,
				},
				Dirs: []string{
					s.DeployDir,
				},
				StatusFn: func(_ context.Context, timeout time.Duration, _ *tls.Config, _ ...string) string {
					return statusByHost(s.GetManageHost(), s.Port, "/login", timeout, c.probeTLSConfig(s))
				},
				UptimeFn: func(_ context.Context, timeout time.Duration, _ *tls.Config) time.Duration {
					return UptimeByHost(s.GetManageHost(), s.Port, timeout, c.probeTLSConfig(s), "")
				},
				Component: c,
			},
			topo: c.Topology,
		})
	}
	return ins
}

// probeTLSConfig returns the TLS config for the status and uptime probes of s,
// or nil if s serves plain HTTP.
//
// TiUP does not set up TLS for Grafana (see setTLSConfig), so its certificate
// is not issued by the cluster CA, and the probe connects by manage host, which
// the certificate may not name. The probes send no credentials, so the
// certificate is not verified, as with the plain HTTP probe.
func (c *GrafanaComponent) probeTLSConfig(s *GrafanaSpec) *tls.Config {
	protocol := s.mergedConfig(c.GetGrafanaConfig())["server.protocol"]
	if protocol != "https" && protocol != "h2" {
		return nil
	}
	return &tls.Config{InsecureSkipVerify: true}
}

// GrafanaInstance represent the grafana instance
type GrafanaInstance struct {
	BaseInstance
	topo Topology
}

// InitConfig implement Instance interface
func (i *GrafanaInstance) InitConfig(
	ctx context.Context,
	e ctxt.Executor,
	clusterName,
	clusterVersion,
	deployUser string,
	paths meta.DirPaths,
) error {
	gOpts := *i.topo.BaseTopo().GlobalOptions
	if err := i.BaseInstance.InitConfig(ctx, e, gOpts, deployUser, paths); err != nil {
		return err
	}

	// transfer run script
	cfg := &scripts.GrafanaScript{DeployDir: paths.Deploy}

	fp := filepath.Join(paths.Cache, fmt.Sprintf("run_grafana_%s_%d.sh", i.GetHost(), i.GetPort()))
	if err := cfg.ConfigToFile(fp); err != nil {
		return err
	}

	dst := filepath.Join(paths.Deploy, "scripts", "run_grafana.sh")
	if err := e.Transfer(ctx, fp, dst, false, 0, false); err != nil {
		return err
	}

	if _, _, err := e.Execute(ctx, "chmod +x "+dst, false); err != nil {
		return err
	}

	// transfer config
	spec := i.InstanceSpec.(*GrafanaSpec)
	fp = filepath.Join(paths.Cache, fmt.Sprintf("grafana_%s_%d.ini", i.GetHost(), i.GetPort()))
	if err := config.NewGrafanaConfig(i.GetHost(), paths.Deploy).
		WithPort(uint64(i.GetPort())).
		WithUsername(spec.Username).
		WithPassword(spec.Password).
		WithAnonymousenable(spec.AnonymousEnable).
		WithRootURL(spec.RootURL).
		WithDomain(spec.Domain).
		WithDefaultTheme(spec.DefaultTheme).
		WithOrgName(spec.OrgName).
		WithOrgRole(spec.OrgRole).
		ConfigToFile(fp); err != nil {
		return err
	}

	// doesn't work
	if _, err := i.setTLSConfig(ctx, false, nil, paths); err != nil {
		return err
	}

	err := mergeAdditionalGrafanaConf(fp, spec.mergedConfig(i.topo.GetGrafanaConfig()))
	if err != nil {
		return err
	}

	dst = filepath.Join(paths.Deploy, "conf", "grafana.ini")
	if err := e.Transfer(ctx, fp, dst, false, 0, false); err != nil {
		return err
	}
	if err := i.installDashboards(ctx, e, paths.Deploy, clusterName, clusterVersion); err != nil {
		return errors.Annotate(err, "install dashboards")
	}

	// initial dashboards/*.json
	if err := i.initDashboards(ctx, e, i.InstanceSpec.(*GrafanaSpec), paths, clusterName); err != nil {
		return errors.Annotate(err, "initial dashboards")
	}

	// transfer dashboard.yml
	fp = filepath.Join(paths.Cache, fmt.Sprintf("dashboard_%s.yml", i.GetHost()))
	if err := config.NewDashboardConfig(clusterName, paths.Deploy).ConfigToFile(fp); err != nil {
		return err
	}
	dst = filepath.Join(paths.Deploy, "provisioning", "dashboards", "dashboard.yml")
	if err := i.TransferLocalConfigFile(ctx, e, fp, dst); err != nil {
		return err
	}

	// Get the grafana spec
	spec = i.InstanceSpec.(*GrafanaSpec)

	// Get monitors
	topo := reflect.ValueOf(i.topo)
	if topo.Kind() == reflect.Pointer {
		topo = topo.Elem()
	}
	val := topo.FieldByName("Monitors")
	if (val == reflect.Value{}) {
		return errors.Errorf("field Monitors not found in topology: %v", topo)
	}
	monitors := val.Interface().([]*PrometheusSpec)
	// transfer datasource.yml
	if len(monitors) == 0 {
		return errors.New("no prometheus found in topology")
	}

	// Create datasources configuration
	datasources := make([]*config.DatasourceConfig, 0)

	// Determine which datasource is default based on Grafana spec
	vmIsDefault := spec.UseVMAsDatasource && monitors[0].PromRemoteWriteToVM
	promIsDefault := !vmIsDefault

	// Add Prometheus datasource
	promDatasource := config.NewDatasourceConfig(
		clusterName,
		// not support tls
		fmt.Sprintf("http://%s", utils.JoinHostPort(monitors[0].Host, monitors[0].Port)),
	).WithIsDefault(promIsDefault)
	datasources = append(datasources, promDatasource)

	// Add VM datasource if enabled
	if monitors[0].PromRemoteWriteToVM && monitors[0].NgPort > 0 {
		vmDatasource := config.NewDatasourceConfig(
			fmt.Sprintf("%s-vm", clusterName),
			// not support tls
			fmt.Sprintf("http://%s", utils.JoinHostPort(monitors[0].Host, monitors[0].NgPort)),
		).WithIsDefault(vmIsDefault)
		datasources = append(datasources, vmDatasource)
	}

	// Write datasources configuration
	fp = filepath.Join(paths.Cache, fmt.Sprintf("datasource_%s.yml", i.GetHost()))
	content := bytes.NewBuffer(nil)

	// Create a map to hold all datasources
	datasourceMap := map[string]any{
		"Datasources": datasources,
	}

	// Create a template for the datasource configuration
	tpl, err := embed.ReadTemplate(path.Join("templates", "config", "datasource.yml.tpl"))
	if err != nil {
		return err
	}

	tmpl, err := template.New("Datasource").Parse(string(tpl))
	if err != nil {
		return err
	}

	if err := tmpl.Execute(content, datasourceMap); err != nil {
		return err
	}

	if err := utils.WriteFile(fp, content.Bytes(), 0644); err != nil {
		return err
	}

	dst = filepath.Join(paths.Deploy, "provisioning", "datasources", "datasource.yml")
	return i.TransferLocalConfigFile(ctx, e, fp, dst)
}

// setTLSConfig set TLS Config to support enable/disable TLS
func (i *GrafanaInstance) setTLSConfig(ctx context.Context, enableTLS bool, configs map[string]any, paths meta.DirPaths) (map[string]any, error) {
	return nil, nil
}

func (i *GrafanaInstance) initDashboards(ctx context.Context, e ctxt.Executor, spec *GrafanaSpec, paths meta.DirPaths, clusterName string) error {
	dashboardsDir := filepath.Join(paths.Deploy, "dashboards")
	if spec.DashboardDir != "" {
		return i.TransferLocalConfigDir(ctx, e, spec.DashboardDir, dashboardsDir, func(name string) bool {
			return strings.HasSuffix(name, ".json")
		})
	}

	cmds := []string{
		"mkdir -p %[1]s",
		`find %[1]s -maxdepth 1 -type f -name "*.json" -delete`,
		`find %[2]s/bin -maxdepth 1 -type f -name "*.json" -exec cp {} %[1]s \;`,
	}
	_, stderr, err := e.Execute(ctx, fmt.Sprintf(strings.Join(cmds, " && "), dashboardsDir, paths.Deploy), false)
	if err != nil {
		return errors.Annotatef(err, "stderr: %s", string(stderr))
	}

	// Get the monitor component to check if VM is the default datasource
	topo := reflect.ValueOf(i.topo)
	if topo.Kind() == reflect.Pointer {
		topo = topo.Elem()
	}
	val := topo.FieldByName("Monitors")
	if (val == reflect.Value{}) {
		return errors.Errorf("field Monitors not found in topology: %v", topo)
	}

	// Determine which datasource to use in dashboards
	datasourceName := clusterName
	monitors := val.Interface().([]*PrometheusSpec)
	if len(monitors) > 0 && monitors[0].PromRemoteWriteToVM && monitors[0].NgPort > 0 && (spec.UseVMAsDatasource) {
		datasourceName = fmt.Sprintf("%s-vm", clusterName)
	}

	// Deal with the cluster name and datasource
	// Replace literal dashboard placeholders first. The datasource name can contain
	// "test-cluster" (for example, "test-cluster-vm"), so replacing these literals
	// after datasource placeholders would rewrite the generated name a second time.
	for _, cmd := range []string{
		`find %s -type f -exec sed -i 's/test-cluster/%s/g' {} \;`,
		`find %s -type f -exec sed -i 's/Test-Cluster/%s/g' {} \;`,
		`find %s -type f -exec sed -i 's/\${DS_.*-CLUSTER}/%s/g' {} \;`,
		`find %s -type f -exec sed -i 's/DS_.*-CLUSTER/%s/g' {} \;`,
		`find %s -type f -exec sed -i 's/\${DS_LIGHTNING}/%s/g' {} \;`,
		`find %s -type f -exec sed -i 's/DS_LIGHTNING/%s/g' {} \;`,
	} {
		cmd := fmt.Sprintf(cmd, dashboardsDir, datasourceName)
		_, stderr, err := e.Execute(ctx, cmd, false)
		if err != nil {
			return errors.Annotatef(err, "stderr: %s", string(stderr))
		}
	}

	return nil
}

// We only really installDashboards for dm cluster because the dashboards(*.json) packed with
// the grafana component is designed for tidb cluster (the dm cluster use the same cluster
// component with tidb cluster), and the dashboards for dm cluster is packed in the dm-master
// component. So if deploying tidb cluster, the dashboards is correct, if deploying dm cluster,
// we should remove dashboards for tidb and install dashboards for dm.
func (i *GrafanaInstance) installDashboards(ctx context.Context, e ctxt.Executor, deployDir, clusterName, clusterVersion string) error {
	if i.topo.Type() != TopoTypeDM {
		return nil
	}

	tmp := filepath.Join(deployDir, "_tiup_tmp")
	_, stderr, err := e.Execute(ctx, fmt.Sprintf("mkdir -p %s", tmp), false)
	if err != nil {
		return errors.Annotatef(err, "stderr: %s", string(stderr))
	}

	srcPath := PackagePath(GetDMMasterPackageName(i.topo), clusterVersion, i.OS(), i.Arch())
	dstPath := filepath.Join(tmp, filepath.Base(srcPath))
	err = e.Transfer(ctx, srcPath, dstPath, false, 0, false)
	if err != nil {
		return err
	}

	cmd := fmt.Sprintf(`tar --no-same-owner -zxf %s -C %s && rm %s`, dstPath, tmp, dstPath)
	_, stderr, err = e.Execute(ctx, cmd, false)
	if err != nil {
		return errors.Annotatef(err, "stderr: %s", string(stderr))
	}

	// copy dm-master/scripts/*.json
	targetDir := filepath.Join(deployDir, "bin")
	cmds := []string{
		"mkdir -p %[1]s",
		`find %[1]s -maxdepth 1 -type f -name "*.json" -delete`,
		`find %[2]s/dm-master/scripts -type f -name "*.json" -exec cp {} %[1]s \;`,
		"rm -rf %[2]s",
	}
	_, stderr, err = e.Execute(ctx, fmt.Sprintf(strings.Join(cmds, " && "), targetDir, tmp), false)
	if err != nil {
		return errors.Annotatef(err, "stderr: %s", string(stderr))
	}

	return nil
}

// ScaleConfig deploy temporary config on scaling
func (i *GrafanaInstance) ScaleConfig(
	ctx context.Context,
	e ctxt.Executor,
	topo Topology,
	clusterName string,
	clusterVersion string,
	deployUser string,
	paths meta.DirPaths,
) error {
	s := i.topo
	defer func() { i.topo = s }()
	i.topo = topo.Merge(i.topo)
	return i.InitConfig(ctx, e, clusterName, clusterVersion, deployUser, paths)
}

// GrafanaConfig returns the settings a Grafana instance runs with: the global
// Grafana settings of its topology, overridden by the instance's own. The map
// is a new one: the overrides of an instance must not go into the global
// settings, from where every Grafana the same command handles afterwards would
// take them for its own.
func GrafanaConfig(topo Topology, grafana *GrafanaSpec) map[string]string {
	config := maps.Clone(topo.GetGrafanaConfig())
	if config == nil {
		config = make(map[string]string)
	}
	maps.Copy(config, grafana.Config)
	return config
}

func mergeAdditionalGrafanaConf(source string, addition map[string]string) error {
	bytes, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	result, err := ini.Load(bytes)
	if err != nil {
		return err
	}
	for k, v := range addition {
		// convert "log.file.level to [log.file] level"
		for i := len(k) - 1; i >= 0; i-- {
			if k[i] == '.' {
				result.Section(k[:i]).Key(k[i+1:]).SetValue(v)
				break
			}
		}
	}
	return result.SaveTo(source)
}
