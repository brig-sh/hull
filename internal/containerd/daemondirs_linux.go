// Copyright (c) 2026, NOFire AI
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build linux

package containerd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/plugins"
)

// Where containerd keeps its data and its state when its configuration says
// nothing else.
const (
	defaultDaemonRoot   = "/var/lib/containerd"
	defaultDaemonState  = "/run/containerd"
	defaultDaemonConfig = "/etc/containerd/config.toml"
)

// procRoot is where the daemon's command line is read. A variable, so a test
// gives a /proc of its own.
var procRoot = "/proc"

// DaemonDirs returns the directories the daemon behind c keeps its data and
// its state in, as the daemon reports them: the root its content store and
// metadata live under, every snapshotter's root, and the state directory its
// configuration names, which introspection does not report. The defaults,
// /var/lib/containerd and /run/containerd, are always in the list. An
// --exec-host binary must not lie in any of them, where an instance's root
// file system and its bundle are.
func DaemonDirs(ctx context.Context, c *client.Client) ([]string, error) {
	dirs := []string{defaultDaemonRoot, defaultDaemonState}
	resp, err := c.IntrospectionService().Plugins(ctx)
	if err != nil {
		return nil, fmt.Errorf("ask containerd where it keeps its data: %w", err)
	}
	for _, p := range resp.GetPlugins() {
		ex := p.GetExports()
		switch {
		case p.GetType() == string(plugins.ContentPlugin) && ex["root"] != "":
			dirs = append(dirs, filepath.Dir(ex["root"]))
		case p.GetType() == string(plugins.MetadataPlugin) && ex["path"] != "":
			dirs = append(dirs, filepath.Dir(filepath.Dir(ex["path"])))
		case p.GetType() == string(plugins.SnapshotPlugin) && ex[plugins.SnapshotterRootDir] != "":
			dirs = append(dirs, ex[plugins.SnapshotterRootDir])
		}
	}
	srv, err := c.IntrospectionService().Server(ctx)
	if err != nil {
		return nil, fmt.Errorf("ask containerd for its pid: %w", err)
	}
	if state := daemonStateDir(int(srv.GetPid())); state != "" {
		dirs = append(dirs, state)
	}
	out := dirs[:0]
	for _, d := range dirs {
		if filepath.IsAbs(d) {
			out = append(out, filepath.Clean(d))
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// daemonStateDir returns the state directory of the containerd with pid:
// its --state flag, else the top-level state of its --config file, else of
// the default configuration, or "" when none of them names one. A pid of 0,
// a daemon in another PID namespace, has no command line here.
func daemonStateDir(pid int) string {
	if pid <= 0 {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return ""
	}
	args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
	config := defaultDaemonConfig
	for i := 1; i < len(args); i++ {
		name, value, hasValue := strings.Cut(args[i], "=")
		if !hasValue && i+1 < len(args) {
			value = args[i+1]
		}
		switch name {
		case "--state":
			return value
		case "--config", "-c":
			config = value
		}
	}
	data, err := os.ReadFile(config)
	if err != nil {
		return ""
	}
	return topLevelString(data, "state")
}

// topLevelString returns the string value of key in the top-level table of
// a TOML file, or "". It reads `key = "value"` lines before the first table
// header, which is where containerd's root and state are written.
func topLevelString(data []byte, key string) string {
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		s := strings.TrimSpace(string(line))
		if strings.HasPrefix(s, "[") {
			return ""
		}
		k, v, ok := strings.Cut(s, "=")
		if !ok || strings.TrimSpace(k) != key {
			continue
		}
		v = strings.TrimSpace(v)
		if unq, err := strconv.Unquote(v); err == nil {
			return unq
		}
		if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
			return v[1 : len(v)-1]
		}
	}
	return ""
}
