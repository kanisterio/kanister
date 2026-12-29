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
	"time"

	"gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/kanisterio/kanister/pkg/kandojob"
)

type BuildSuite struct{}

var _ = check.Suite(&BuildSuite{})

func buildPod(c *check.C, settings *Settings, op kandojob.Operation, stream Stream, text string, override map[string]any, tools bool) *corev1.Pod {
	p, err := specOf(op, stream, args(c, text)).parse()
	c.Assert(err, check.IsNil)
	spec, err := p.merge(settings, override)
	c.Assert(err, check.IsNil)
	c.Assert(checkLimits(settings, spec), check.IsNil)
	return p.complete(settings, spec, podOptions{
		name: "job", namespace: "backups", timeout: time.Hour, mountTools: tools,
		labels: map[string]string{"a": "b"}, annotations: map[string]string{"c": "d"},
	})
}

func (s *BuildSuite) TestBackupPod(c *check.C) {
	st := parseSettings(c, `{kando: {image: kando:1}, pod: {dnsPolicy: Default, schedulerName: mine, hostUsers: false, hostAliases: [{ip: 1.2.3.4}]}}`)
	pod := buildPod(c, st, kandojob.OperationBackup, StreamStdout, goodSpec, nil, false)
	c.Assert(pod.Name, check.Equals, "job")
	c.Assert(pod.Labels, check.DeepEquals, map[string]string{"a": "b"})
	c.Assert(pod.Annotations, check.DeepEquals, map[string]string{"c": "d"})
	spec := pod.Spec
	c.Assert(spec.RestartPolicy, check.Equals, corev1.RestartPolicyNever)
	c.Assert(*spec.ActiveDeadlineSeconds, check.Equals, int64(3600))
	c.Assert(*spec.AutomountServiceAccountToken, check.Equals, false)
	c.Assert(*spec.EnableServiceLinks, check.Equals, false)
	c.Assert(spec.ShareProcessNamespace, check.IsNil)
	c.Assert(*spec.SecurityContext.RunAsNonRoot, check.Equals, true)
	c.Assert(spec.DNSPolicy, check.Equals, corev1.DNSDefault)
	c.Assert(spec.SchedulerName, check.Equals, "mine")
	c.Assert(*spec.HostUsers, check.Equals, false)
	c.Assert(spec.HostAliases, check.HasLen, 1)
	c.Assert(spec.NodeSelector, check.DeepEquals, map[string]string{"workload": "backup"})

	c.Assert(spec.Containers, check.HasLen, 1)
	backup := spec.Containers[0]
	c.Assert(backup.Name, check.Equals, "backup")
	c.Assert(backup.Command, check.DeepEquals, []string{"/kanister/kando-pipe", "send", "--", "pg_dump"})
	c.Assert(backup.Args, check.DeepEquals, []string{"--format=custom", "$$HOME $$(X)"})
	c.Assert(*backup.SecurityContext.RunAsUser, check.Equals, int64(999))
	c.Assert(backup.Env[len(backup.Env)-1], check.DeepEquals, corev1.EnvVar{Name: "KANISTER_DATA_SOCKET", Value: "/kanister/data.sock"})
	c.Assert(backup.RestartPolicy, check.IsNil)

	c.Assert(spec.InitContainers, check.HasLen, 2)
	install, kando := spec.InitContainers[0], spec.InitContainers[1]
	c.Assert(install.Command, check.DeepEquals, []string{"/kando-pipe", "install", "/kanister"})
	c.Assert(kando.Name, check.Equals, "kando")
	c.Assert(*kando.RestartPolicy, check.Equals, corev1.ContainerRestartPolicyAlways)
	c.Assert(kando.Resources.Limits.Memory().String(), check.Equals, "1Gi")
	for _, k := range []corev1.Container{install, kando} {
		c.Assert(k.Image, check.Equals, "kando:1")
		c.Assert(*k.SecurityContext.ReadOnlyRootFilesystem, check.Equals, true)
	}
	for _, k := range []corev1.Container{install, kando, backup} {
		c.Assert(*k.SecurityContext.AllowPrivilegeEscalation, check.Equals, false)
		c.Assert(*k.SecurityContext.RunAsNonRoot, check.Equals, true)
		c.Assert(k.SecurityContext.Capabilities.Drop, check.DeepEquals, []corev1.Capability{"ALL"})
		c.Assert(k.SecurityContext.SeccompProfile.Type, check.Equals, corev1.SeccompProfileTypeRuntimeDefault)
	}

	// Only kando sees the credentials, the settings and its own state.
	users := map[string][]string{}
	for _, k := range []corev1.Container{install, kando, backup} {
		for _, m := range k.VolumeMounts {
			users[m.Name] = append(users[m.Name], k.Name)
		}
	}
	c.Assert(users, check.DeepEquals, map[string][]string{
		"kanister-shared":      {"copy-kando-pipe", "kando", "backup"},
		"kanister-state":       {"kando"},
		"kanister-job":         {"kando"},
		"kanister-credentials": {"kando"},
		"login":                {"backup"},
	})
	c.Assert(spec.Volumes, check.HasLen, 6)
}

func (s *BuildSuite) TestStreams(c *check.C) {
	st := parseSettings(c, "")
	pod := buildPod(c, st, kandojob.OperationRestore, StreamStdin, `{container: {image: a, command: [psql]}}`, nil, true)
	restore := pod.Spec.Containers[0]
	c.Assert(restore.Name, check.Equals, "restore")
	c.Assert(restore.Command, check.DeepEquals, []string{"/kanister-tools/kando-pipe", "receive", "--", "psql"})
	c.Assert(pod.Spec.InitContainers, check.HasLen, 1)
	tools := pod.Spec.Volumes[len(pod.Spec.Volumes)-1]
	c.Assert(tools.Image.Reference, check.Equals, st.Kando.Image)

	pod = buildPod(c, st, kandojob.OperationBackup, StreamSocket, `{container: {image: a, args: [x]}}`, nil, false)
	c.Assert(pod.Spec.Containers[0].Command, check.HasLen, 0)
	c.Assert(pod.Spec.Containers[0].Args, check.DeepEquals, []string{"x"})
}

func (s *BuildSuite) TestLaterLevelsWin(c *check.C) {
	st := parseSettings(c, `
kando: {resources: {requests: {memory: 100Mi, cpu: 1}}}
defaults:
  container: {imagePullPolicy: Always, resources: {limits: {memory: 1Gi, cpu: 1}}, securityContext: {runAsUser: 5, runAsGroup: 6}}
  pod: {nodeSelector: {zone: a, disk: ssd}, tolerations: [{key: admin}], runtimeClassName: gvisor, imagePullSecrets: [{name: pull}], priorityClassName: low}
`)
	pod := buildPod(c, st, kandojob.OperationBackup, StreamStdout, `
container:
  image: a
  command: [b]
  env: [{name: Z, value: "1"}, {name: A, value: "2"}]
  resources: {limits: {memory: 2Gi}}
  securityContext: {runAsUser: 7}
pod: {nodeSelector: {disk: hdd}, tolerations: [{key: blueprint}]}
kandoResources: {requests: {memory: 200Mi}}
`, args(c, `
nodeSelector: {node: x}
containers:
- {name: backup, resources: {limits: {memory: 3Gi}}}
- {name: restore, resources: {limits: {memory: 9Gi}}}
- {name: kando, resources: {requests: {cpu: 2}}}
`), false)
	spec := pod.Spec
	c.Assert(spec.NodeSelector, check.DeepEquals, map[string]string{"zone": "a", "disk": "hdd", "node": "x"})
	c.Assert(spec.Tolerations, check.DeepEquals, []corev1.Toleration{{Key: "blueprint"}})
	c.Assert(*spec.RuntimeClassName, check.Equals, "gvisor")
	c.Assert(spec.ImagePullSecrets, check.DeepEquals, []corev1.LocalObjectReference{{Name: "pull"}})
	c.Assert(spec.PriorityClassName, check.Equals, "low")
	backup, kando := spec.Containers[0], spec.InitContainers[1]
	c.Assert(spec.Containers, check.HasLen, 1)
	c.Assert(backup.ImagePullPolicy, check.Equals, corev1.PullAlways)
	c.Assert(backup.Resources.Limits.Memory().String(), check.Equals, "3Gi")
	c.Assert(backup.Resources.Limits.Cpu().String(), check.Equals, "1")
	c.Assert(*backup.SecurityContext.RunAsUser, check.Equals, int64(7))
	c.Assert(*backup.SecurityContext.RunAsGroup, check.Equals, int64(6))
	c.Assert(backup.Env[0].Name, check.Equals, "Z")
	c.Assert(kando.Resources.Requests.Memory().String(), check.Equals, "200Mi")
	c.Assert(kando.Resources.Requests.Cpu().String(), check.Equals, "2")
}

func (s *BuildSuite) TestOverrideIsLimited(c *check.C) {
	p, err := specOf(kandojob.OperationBackup, StreamSocket, args(c, `{container: {image: a}}`)).parse()
	c.Assert(err, check.IsNil)
	for text, want := range map[string]string{
		`{containers: [{name: backup, image: b}]}`: `.*unknown field "containers\[0\].image".*`,
		`{containers: [{name: other}]}`:            `.*can't change the container "other".*`,
		`{serviceAccountName: x}`:                  ".*serviceAccountName.*",
		`{volumes: []}`:                            ".*volumes.*",
		`{initContainers: []}`:                     ".*initContainers.*",
		`{securityContext: {}}`:                    ".*securityContext.*",
		`{runtimeClassName: x}`:                    ".*runtimeClassName.*",
	} {
		_, err := p.merge(parseSettings(c, ""), args(c, text))
		c.Assert(err, check.ErrorMatches, "(?s)"+want)
	}
}

func (s *BuildSuite) TestLimits(c *check.C) {
	const settings = `
maxResources: {memory: 2Gi, cpu: 2}
allowedImages: ["ok/*"]
allowedPriorityClasses: [low]
defaults: {pod: {priorityClassName: standard}}
`
	limits := func(text, override string) (*corev1.PodSpec, error) {
		st := parseSettings(c, settings)
		p, err := specOf(kandojob.OperationBackup, StreamSocket, args(c, text)).parse()
		c.Assert(err, check.IsNil)
		spec, err := p.merge(st, args(c, override))
		c.Assert(err, check.IsNil)
		return spec, checkLimits(st, spec)
	}
	spec, err := limits(`{container: {image: ok/a, resources: {requests: {cpu: 1}, limits: {memory: 1Gi}}}, pod: {priorityClassName: low}}`, "{}")
	c.Assert(err, check.IsNil)
	backup := spec.Containers[0].Resources
	c.Assert(backup.Limits.Cpu().String(), check.Equals, "2")
	c.Assert(backup.Limits.Memory().String(), check.Equals, "1Gi")
	c.Assert(backup.Requests.Cpu().String(), check.Equals, "1")
	kando := spec.InitContainers[0].Resources
	c.Assert(kando.Limits.Memory().String(), check.Equals, "2Gi")
	c.Assert(kando.Requests.Memory().String(), check.Equals, "0")
	_, err = limits(`{container: {image: ok/a}}`, "{}")
	c.Assert(err, check.IsNil)

	for _, tc := range []struct{ text, override, want string }{
		{`{container: {image: bad/a}}`, "{}", ".*bad/a isn't on the list.*"},
		{`{container: {image: ""}}`, "{}", ".*image is required.*"},
		{`{container: {image: ok/a}, pod: {priorityClassName: high}}`, "{}", ".*high isn't allowed.*"},
		{`{container: {image: ok/a}}`, "{priorityClassName: high}", ".*high isn't allowed.*"},
		{`{container: {image: ok/a, resources: {requests: {cpu: 3}}}}`, "{}", `.*backup asks for more cpu \(3\) than the maximum \(2\).*`},
		{`{container: {image: ok/a}}`, "{containers: [{name: kando, resources: {limits: {memory: 3Gi}}}]}", ".*kando asks for more memory.*"},
	} {
		_, err := limits(tc.text, tc.override)
		c.Assert(err, check.ErrorMatches, "(?s)"+tc.want)
	}
}

func (s *BuildSuite) TestInjectedContainers(c *check.C) {
	asked := buildPod(c, parseSettings(c, ""), kandojob.OperationBackup, StreamStdout, goodSpec, nil, false)
	created := asked.DeepCopy()
	c.Assert(injected(asked, created), check.HasLen, 0)
	created.Spec.InitContainers = append(created.Spec.InitContainers, corev1.Container{Name: "mesh-init"})
	created.Spec.Containers = append(created.Spec.Containers, corev1.Container{Name: "mesh"})
	created.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug"}}}
	c.Assert(injected(asked, created), check.DeepEquals, []string{"mesh-init", "mesh", "debug"})
}
