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

package module

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSystemdCheckActive(t *testing.T) {
	const unit = "prometheus-9090.service"
	dir := t.TempDir()
	// The login shell cannot see the service. Only the shell running the
	// systemd module can check its state and reload it.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "systemctl"), []byte(`#!/bin/sh
echo "$SCOPE $*" >> "$TRACE"
case "$1" in
    daemon-reload) exit 0 ;;
    is-active)
        if [ "$SCOPE" = login ]; then echo failed; exit 3; fi
        echo "$STATE"
        case "$STATE" in active|reloading) exit 0 ;; *) exit 3 ;; esac ;;
    reload) exit "$RELOAD_STATUS" ;;
    *) exit 1 ;;
esac
`), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SCOPE", "login")
	mod := NewSystemdModule(SystemdModuleConfig{
		Unit: unit, Action: "reload", ReloadDaemon: true, CheckActive: true,
	})
	require.True(t, mod.sudo)

	for _, tc := range []struct {
		state        string
		reloadStatus string
	}{
		{"active", "0"},
		{"inactive", "0"},
		{"reloading", "0"},
		{"failed", "0"},
		{"active", "1"},
	} {
		t.Run(tc.state+"/reload="+tc.reloadStatus, func(t *testing.T) {
			trace := filepath.Join(t.TempDir(), "trace")
			t.Setenv("TRACE", trace)
			t.Setenv("STATE", tc.state)
			t.Setenv("RELOAD_STATUS", tc.reloadStatus)

			// Reproduce the SSH executor's double-quoted bash -c wrapper
			// without requiring sudo or a running systemd.
			out, err := exec.Command("bash", "-c", `SCOPE=service bash -c "`+mod.cmd+`"`).CombinedOutput()
			if tc.reloadStatus == "0" {
				require.NoError(t, err, string(out))
			} else {
				require.Error(t, err)
			}
			got, err := os.ReadFile(trace)
			require.NoError(t, err)
			want := "service daemon-reload\nservice is-active " + unit + "\n"
			if tc.state == "active" {
				want += "service reload " + unit + "\n"
			}
			require.Equal(t, want, string(got))
		})
	}
}
