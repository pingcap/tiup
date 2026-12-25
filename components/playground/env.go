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

package main

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"

	"github.com/pingcap/errors"
)

// The command server only obeys requests that carry the token in commandTokenFile, which only the user who started the
// playground can read.
const (
	commandTokenFile   = "command-token"
	commandTokenHeader = "X-TiUP-Playground-Token"
)

func createCommandToken(dir string) (string, error) {
	name := filepath.Join(dir, commandTokenFile)
	// A new file, so that the mode of an old one does not matter.
	if err := os.Remove(name); err != nil && !os.IsNotExist(err) {
		return "", errors.AddStack(err)
	}
	// Not utils.WriteFile: it adds the permissions of the directory.
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", errors.AddStack(err)
	}
	token := rand.Text()
	_, err = f.WriteString(token)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return token, errors.AddStack(err)
}

// loadCommandToken returns "" for a playground of an older version, which has no token.
func loadCommandToken(dir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, commandTokenFile))
	if err != nil && !os.IsNotExist(err) {
		return "", errors.AddStack(err)
	}
	return strings.TrimSpace(string(data)), nil
}

// targetTag find the target playground we want to send the command.
// first try the tag of current instance, then find the first playground.
// so, if running multi playground, you must specify the tag to send the command to.
// note the flowing two instance will use two different tag.
// 1. tiup playground
// 2. tiup playground display
func targetTag() (port int, token string, err error) {
	port, err = loadPort(dataDir)
	if err == nil {
		token, err = loadCommandToken(dataDir)
		return port, token, err
	}
	err = nil

	var tokenErr error
	_ = filepath.Walk(filepath.Dir(dataDir), func(path string, info os.FileInfo, err error) error {
		if port != 0 {
			return filepath.SkipDir
		}

		// ignore error
		if err != nil {
			return nil
		}

		if !info.IsDir() {
			return nil
		}

		if port, _ = loadPort(path); port != 0 {
			token, tokenErr = loadCommandToken(path)
		}
		return nil
	})

	if port == 0 {
		return 0, "", errors.Errorf("no playground running")
	}

	return port, token, tokenErr
}
