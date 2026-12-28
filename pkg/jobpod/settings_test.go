// Copyright 2026 The Kanister Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package jobpod

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"
)

func Test(t *testing.T) { check.TestingT(t) }

type SettingsSuite struct{}

var _ = check.Suite(&SettingsSuite{})

// settingsFile writes settings and makes LoadSettings use them.
func settingsFile(c *check.C, yaml string) (undo func()) {
	path := filepath.Join(c.MkDir(), "settings.yaml")
	c.Assert(os.WriteFile(path, []byte(yaml), 0o600), check.IsNil)
	return setEnv(c, SettingsFileEnv, path)
}

func setEnv(c *check.C, name, value string) (undo func()) {
	old, had := os.LookupEnv(name)
	c.Assert(os.Setenv(name, value), check.IsNil)
	return func() {
		if had {
			_ = os.Setenv(name, old)
			return
		}
		_ = os.Unsetenv(name)
	}
}

func parseSettings(c *check.C, yaml string) *Settings {
	s, err := ParseSettings([]byte(yaml))
	c.Assert(err, check.IsNil)
	return s
}

func (s *SettingsSuite) TestDefaults(c *check.C) {
	defer setEnv(c, SettingsFileEnv, "")()
	st, err := LoadSettings()
	c.Assert(err, check.IsNil)
	c.Assert(st.DefaultTimeout.Duration, check.Equals, 24*time.Hour)
	c.Assert(strings.HasPrefix(st.Kando.Image, "ghcr.io/kanisterio/kando:"), check.Equals, true)
	c.Assert(st.PipeDelivery, check.Equals, PipeDeliveryInitContainer)
	c.Assert(st.FailedPods.Policy, check.Equals, FailedPodsForTime)
	c.Assert(st.FailedPods.TTL.Duration, check.Equals, time.Hour)
	c.Assert(*st.FailedPods.Keep, check.Equals, 1)
	c.Assert(st.AppEventsEnabled(), check.Equals, true)
	c.Assert(st.FileBackups, check.Equals, false)
	c.Assert(st.Namespace, check.Equals, "")
}

func (s *SettingsSuite) TestLoad(c *check.C) {
	defer settingsFile(c, `
namespace: backups
defaultTimeout: 2h
appEvents: false
kando: {image: my/kando:1, imagePullPolicy: Always, resources: {limits: {memory: 1Gi}}}
maxResources: {memory: 4Gi}
defaults:
  container: {securityContext: {runAsUser: 1000}}
  pod: {nodeSelector: {a: b}, imagePullSecrets: [{name: pull}]}
pod: {dnsPolicy: None, hostUsers: false}
failedPods: {policy: keepLast, keep: 0, ttl: 0s}
`)()
	st, err := LoadSettings()
	c.Assert(err, check.IsNil)
	c.Assert(st.Namespace, check.Equals, "backups")
	c.Assert(st.DefaultTimeout.Duration, check.Equals, 2*time.Hour)
	c.Assert(st.AppEventsEnabled(), check.Equals, false)
	c.Assert(st.Kando.ImagePullPolicy, check.Equals, corev1.PullAlways)
	c.Assert(st.Defaults.Pod.NodeSelector, check.DeepEquals, map[string]string{"a": "b"})
	c.Assert(st.Pod.DNSPolicy, check.Equals, corev1.DNSNone)
	c.Assert(st.FailedPods.keepsAny(), check.Equals, false)
	st.FailedPods.Policy = FailedPodsForTime
	c.Assert(st.FailedPods.keepsAny(), check.Equals, false)
}

func (s *SettingsSuite) TestInvalid(c *check.C) {
	for yaml, want := range map[string]string{
		"unknown: 1":                        ".*unknown field.*",
		"defaultTimeout: 1ms":               ".*defaultTimeout.*",
		"pipeDelivery: magic":               ".*pipeDelivery.*",
		"failedPods: {policy: never}":       ".*failedPods.policy.*",
		"failedPods: {ttl: -1s}":            ".*failedPods.ttl.*",
		"failedPods: {keep: -1}":            ".*failedPods.keep.*",
		"defaults: {container: {image: a}}": ".*image.*",
		"defaults: {container: {securityContext: {runAsUser: 0}}}": ".*root.*",
	} {
		_, err := ParseSettings([]byte(yaml))
		c.Assert(err, check.ErrorMatches, "(?s)"+want, check.Commentf(yaml))
	}
	defer setEnv(c, SettingsFileEnv, "/does/not/exist")()
	_, err := LoadSettings()
	c.Assert(err, check.NotNil)
}

func (s *SettingsSuite) TestAllowedImages(c *check.C) {
	for _, tc := range []struct {
		pattern, image string
		allowed        bool
	}{
		{"", "anything", true},
		{"docker.io/library/postgres:*", "postgres:17", true},
		{"docker.io/library/postgres:latest", "postgres", true},
		{"postgres:*", "postgres:17", true},
		{"postgres:*", "evil.example.com/postgres:17", false},
		{"registry.example.com/acme/*", "registry.example.com/acme/tools:1", true},
		{"registry.example.com/acme/*", "registry.example.com/acme-2/tools:1", false},
		{"registry.example.com/acme/*", "x/registry.example.com/acme/tools:1", false},
		{"registry.example.com/*/tools:1*", "registry.example.com/acme/tools:17", true},
		{"registry.example.com/*/tools:*7", "registry.example.com/acme/tools:18", false},
		{"registry.example.com/*/tools*:1", "registry.example.com/acme/other:1", false},
		{"postgres", "postgres:17", false},
		{"a*", "NOT A NAME", false},
	} {
		st := &Settings{}
		if tc.pattern != "" {
			st.AllowedImages = []string{"none", tc.pattern}
		}
		c.Assert(st.imageAllowed(tc.image), check.Equals, tc.allowed, check.Commentf("%s %s", tc.pattern, tc.image))
	}
}
