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
	"strings"
	"testing"

	"github.com/pingcap/tiup/pkg/cluster/spec"
	"github.com/stretchr/testify/require"
)

func TestCommandServerListensOnLoopbackOnly(t *testing.T) {
	p := &Playground{port: 9527}
	require.Equal(t, "127.0.0.1:9527", p.commandAddr())
}

func TestDecodeCommandDropsBinPath(t *testing.T) {
	cmd, err := decodeCommand(strings.NewReader(
		`{"CommandType":"scale-out","ComponentID":"tidb","BinPath":"/bin/sh","ConfigPath":"/tmp/tidb.toml"}`))
	require.NoError(t, err)
	require.Equal(t, ScaleOutCommandType, cmd.CommandType)
	require.Equal(t, "tidb", cmd.ComponentID)
	require.Empty(t, cmd.BinPath)
	// Options the scale-out command line does send are kept.
	require.Equal(t, "/tmp/tidb.toml", cmd.ConfigPath)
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
