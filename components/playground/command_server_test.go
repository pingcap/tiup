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

package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pingcap/tiup/components/playground/instance"
	"github.com/pingcap/tiup/pkg/cluster/spec"
	"github.com/stretchr/testify/require"
)

func TestCommandServerListensOnLoopbackOnly(t *testing.T) {
	p := &Playground{port: 9527}
	require.Equal(t, "127.0.0.1:9527", p.commandAddr())
}

// What the scale-out command line sends arrives unchanged, the binary path (--db.binpath) included.
func TestScaleOutCommandKeepsItsOptions(t *testing.T) {
	cmds := buildCommands(ScaleOutCommandType, &BootOptions{
		TiDB: instance.Config{Num: 1, BinPath: "/opt/tidb-server", ConfigPath: "/opt/tidb.toml"},
	})
	require.Len(t, cmds, 1)
	data, err := json.Marshal(cmds[0])
	require.NoError(t, err)
	cmd, err := decodeCommand(bytes.NewReader(data))
	require.NoError(t, err)
	require.Equal(t, cmds[0], *cmd)
}

func TestCommandServerRequiresToken(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, commandTokenFile)
	require.NoError(t, os.WriteFile(old, []byte("old"), 0o644))
	token, err := createCommandToken(dir)
	require.NoError(t, err)
	require.NotEqual(t, "old", token)
	loaded, err := loadCommandToken(dir)
	require.NoError(t, err)
	require.Equal(t, token, loaded)
	info, err := os.Stat(old)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	post := func(p *Playground, token string) int {
		r := httptest.NewRequest(http.MethodPost, "/command", strings.NewReader(`{"CommandType":"display"}`))
		if token != "" {
			r.Header.Set(commandTokenHeader, token)
		}
		w := httptest.NewRecorder()
		p.commandHandler(w, r)
		return w.Code
	}
	p := NewPlayground(dir, 0)
	require.Equal(t, http.StatusForbidden, post(p, ""), "a playground without a token obeys nobody")
	p.commandToken = token
	require.Equal(t, http.StatusForbidden, post(p, ""))
	require.Equal(t, http.StatusForbidden, post(p, token+"x"))
	require.Equal(t, http.StatusOK, post(p, token))
}

// The token is only published once the playground itself holds the port, where the command line sends it.
func TestTokenFollowsListener(t *testing.T) {
	dir := t.TempDir()
	other, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer other.Close()

	p := NewPlayground(dir, other.Addr().(*net.TCPAddr).Port)
	require.Error(t, p.listenAndServeHTTP())
	require.NoFileExists(t, filepath.Join(dir, commandTokenFile))
}

// The command line finds the port and the token of a running playground in its data directory.
func TestCommandLineSendsToken(t *testing.T) {
	saved := dataDir
	defer func() { dataDir = saved }()
	root := t.TempDir()
	running := filepath.Join(root, "running")
	require.NoError(t, os.Mkdir(running, 0o755))
	token, err := createCommandToken(running)
	require.NoError(t, err)

	p := NewPlayground(running, 0)
	p.commandToken = token
	var codes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		p.commandHandler(rec, r)
		codes = append(codes, rec.Code)
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	defer srv.Close()
	require.NoError(t, dumpPort(filepath.Join(running, "port"), srv.Listener.Addr().(*net.TCPAddr).Port))

	dataDir = running // --tag running
	require.NoError(t, display(nil))
	dataDir = filepath.Join(root, "another") // no tag: the first running playground
	require.NoError(t, display(nil))
	require.Equal(t, []int{http.StatusOK, http.StatusOK}, codes)

	// A rejected command is an error and the ones after it are not sent.
	require.NoError(t, os.Remove(filepath.Join(running, commandTokenFile)))
	require.ErrorContains(t, scaleIn([]int{1, 2}), "403")
	require.Equal(t, []int{http.StatusOK, http.StatusOK, http.StatusForbidden}, codes)

	// A token that cannot be read is reported as such; a directory cannot be read as a file.
	require.NoError(t, os.Mkdir(filepath.Join(running, commandTokenFile), 0o755))
	for _, dataDir = range []string{running, filepath.Join(root, "another")} {
		require.ErrorContains(t, display(nil), commandTokenFile)
	}
	require.Len(t, codes, 3)
}

func TestDecodeCommandMapsTiCDC(t *testing.T) {
	cmd, err := decodeCommand(strings.NewReader(`{"CommandType":"scale-out","ComponentID":"ticdc"}`))
	require.NoError(t, err)
	require.Equal(t, spec.ComponentCDC, cmd.ComponentID)
}

func TestDecodeCommandRejectsOversizedBody(t *testing.T) {
	body := `{"CommandType":"display","ComponentID":"` + strings.Repeat("x", maxCommandBytes) + `"}`
	_, err := decodeCommand(strings.NewReader(body))
	require.ErrorContains(t, err, "larger than")
}
