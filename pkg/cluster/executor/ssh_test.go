// Copyright 2021 PingCAP, Inc.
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

package executor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNativeSSHConfigArgs(t *testing.T) {
	testcases := []struct {
		c *SSHConfig
		s bool
		e string
	}{
		{
			&SSHConfig{
				KeyFile: "id_rsa",
			},
			false,
			"-i id_rsa",
		},
		{
			&SSHConfig{
				Timeout: 60 * time.Second,
				Port:    23,
				KeyFile: "id_rsa",
			},
			false,
			"-p 23 -o ConnectTimeout=60 -i id_rsa",
		},
		{
			&SSHConfig{
				Timeout: 60 * time.Second,
				Port:    23,
				KeyFile: "id_rsa",
			},
			true,
			"-P 23 -o ConnectTimeout=60 -i id_rsa",
		},
		{
			&SSHConfig{
				Timeout:    60 * time.Second,
				KeyFile:    "id_rsa",
				Port:       23,
				Passphrase: "tidb",
			},
			false,
			"sshpass -f $DIR/secret-1 -P passphrase -p 23 -o ConnectTimeout=60 -i id_rsa",
		},
		{
			&SSHConfig{
				Timeout:    60 * time.Second,
				KeyFile:    "id_rsa",
				Port:       23,
				Passphrase: "tidb",
			},
			true,
			"sshpass -f $DIR/secret-1 -P passphrase -P 23 -o ConnectTimeout=60 -i id_rsa",
		},
		{
			&SSHConfig{
				Timeout:  60 * time.Second,
				Password: "tidb",
			},
			true,
			"sshpass -f $DIR/secret-1 -P password -o ConnectTimeout=60",
		},
		{
			&SSHConfig{
				Timeout: 60 * time.Second,
				KeyFile: "id_rsa",
				Proxy: &SSHConfig{
					User:    "root",
					Host:    "proxy1",
					Port:    222,
					KeyFile: "b.id_rsa",
				},
			},
			false,
			"-o ConnectTimeout=60 -i id_rsa -o ProxyCommand=ssh -i b.id_rsa root@proxy1 -p 222 -W %h:%p",
		},
		{
			&SSHConfig{
				Timeout: 60 * time.Second,
				Port:    1203,
				KeyFile: "id_rsa",
				Proxy: &SSHConfig{
					User:    "root",
					Host:    "proxy1",
					Port:    222,
					KeyFile: "b.id_rsa",
					Timeout: 10 * time.Second,
				},
			},
			false,
			"-p 1203 -o ConnectTimeout=60 -i id_rsa -o ProxyCommand=ssh -o ConnectTimeout=10 -i b.id_rsa root@proxy1 -p 222 -W %h:%p",
		},
		{
			&SSHConfig{
				Timeout:  60 * time.Second,
				Password: "pass",
				Proxy: &SSHConfig{
					User:     "root",
					Host:     "proxy1",
					Port:     222,
					Password: "word",
					Timeout:  10 * time.Second,
				},
			},
			false,
			"sshpass -f $DIR/secret-1 -P password -o ConnectTimeout=60 -o ProxyCommand=sshpass -f \"$DIR/secret-2\" -P password ssh -o ConnectTimeout=10 root@proxy1 -p 222 -W %h:%p",
		},
	}

	// A temporary directory with characters that the shell and ssh treat specially.
	special := filepath.Join(t.TempDir(), `it's a\'b "$HOME" 100%h`)
	require.NoError(t, os.Mkdir(special, 0o755))

	e := &NativeSSHExecutor{}
	for _, tmp := range []string{os.TempDir(), special} {
		t.Setenv("TMPDIR", tmp)
		for _, tc := range testcases {
			e.Config = tc.c
			secrets := &secretFiles{}
			args, err := e.configArgs([]string{}, tc.s, secrets)
			require.NoError(t, err)
			want := strings.ReplaceAll(tc.e, `"$DIR/secret-2"`, quoteForProxyCommand(filepath.Join(secrets.dir, "secret-2")))
			want = strings.ReplaceAll(want, "$DIR", secrets.dir)
			require.Equal(t, want, strings.Join(args, " "))
			secrets.remove()
		}
	}
}

// Passwords and passphrases reach sshpass in files only the current user can
// read, never in a process's arguments, and the files are gone afterwards.
func TestNativeSSHSecretsStayOutOfArguments(t *testing.T) {
	e := &NativeSSHExecutor{Config: &SSHConfig{
		Password: "main-secret",
		Proxy: &SSHConfig{
			User:       "root",
			Host:       "proxy1",
			Port:       222,
			KeyFile:    "b.id_rsa",
			Passphrase: "proxy-secret",
		},
	}}
	secrets := &secretFiles{}
	args, err := e.configArgs([]string{}, false, secrets)
	require.NoError(t, err)
	joined := strings.Join(args, " ")
	require.NotContains(t, joined, "main-secret")
	require.NotContains(t, joined, "proxy-secret")

	info, err := os.Stat(secrets.dir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	for i, want := range []string{"main-secret", "proxy-secret"} {
		path := filepath.Join(secrets.dir, fmt.Sprintf("secret-%d", i+1))
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, want, string(data))
	}

	secrets.remove()
	_, err = os.Stat(secrets.dir)
	require.True(t, os.IsNotExist(err))
}

func TestQuoteForProxyCommand(t *testing.T) {
	require.Equal(t, `"/tmp/it's a b"`, quoteForProxyCommand("/tmp/it's a b"))
	require.Equal(t, `"a\\'b"`, quoteForProxyCommand(`a\'b`))
	require.Equal(t, "\"\\\"\\$HOME\\`\"", quoteForProxyCommand("\"$HOME`"))
	require.Equal(t, `"100%%h"`, quoteForProxyCommand("100%h"))
}
