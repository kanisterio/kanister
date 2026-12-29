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
	"reflect"
	"slices"
	"strings"

	"gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"github.com/kanisterio/kanister/pkg/kandojob"
)

type SpecSuite struct{}

var _ = check.Suite(&SpecSuite{})

func fieldNames(t reflect.Type) []string {
	var names []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); name != "" {
			names = append(names, name)
		} else if f.Anonymous {
			names = append(names, fieldNames(f.Type)...)
		}
	}
	return names
}

// TestReviewedFields fails if Kubernetes has a field that nobody has looked at. To
// fix it, decide whether a Blueprint may use the field. Then either add it to the
// type in spec.go, or add it to the list here.
func (s *SpecSuite) TestReviewedFields(c *check.C) {
	for _, tc := range []struct {
		ours, theirs any
		rejected     []string
	}{
		{Container{}, corev1.Container{}, []string{
			"lifecycle", "livenessProbe", "name", "ports", "readinessProbe", "resizePolicy", "restartPolicy",
			"restartPolicyRules", "startupProbe", "stdin", "stdinOnce", "terminationMessagePath",
			"terminationMessagePolicy", "tty", "volumeDevices",
		}},
		{Pod{}, corev1.PodSpec{}, []string{
			"activeDeadlineSeconds", "automountServiceAccountToken", "containers", "dnsConfig", "dnsPolicy",
			"enableServiceLinks", "ephemeralContainers", "hostAliases", "hostIPC", "hostNetwork", "hostPID",
			"hostUsers", "hostname", "hostnameOverride", "initContainers", "nodeName", "os", "overhead",
			"preemptionPolicy", "priority", "readinessGates", "resourceClaims", "resources", "restartPolicy",
			"schedulerName", "schedulingGates", "schedulingGroup", "securityContext", "serviceAccount",
			"serviceAccountName", "setHostnameAsFQDN", "shareProcessNamespace", "subdomain",
			"terminationGracePeriodSeconds",
		}},
		{Volume{}, corev1.Volume{}, []string{
			"awsElasticBlockStore", "azureDisk", "azureFile", "cephfs", "cinder", "csi", "downwardAPI",
			"ephemeral", "fc", "flexVolume", "flocker", "gcePersistentDisk", "gitRepo", "glusterfs",
			"hostPath", "image", "iscsi", "nfs", "persistentVolumeClaim", "photonPersistentDisk",
			"portworxVolume", "projected", "quobyte", "rbd", "scaleIO", "storageos", "vsphereVolume",
		}},
		{VolumeMount{}, corev1.VolumeMount{}, []string{"mountPropagation", "subPathExpr"}},
		{EnvVar{}, corev1.EnvVar{}, nil},
		{EnvVarSource{}, corev1.EnvVarSource{}, []string{"fileKeyRef"}},
		{EnvFromSource{}, corev1.EnvFromSource{}, nil},
		{Resources{}, corev1.ResourceRequirements{}, []string{"claims"}},
		{SecurityContext{}, corev1.SecurityContext{}, []string{
			"appArmorProfile", "privileged", "procMount", "seLinuxOptions", "windowsOptions",
		}},
	} {
		ours := fieldNames(reflect.TypeOf(tc.ours))
		theirs := fieldNames(reflect.TypeOf(tc.theirs))
		slices.Sort(theirs)
		reviewed := slices.Concat(ours, tc.rejected)
		slices.Sort(reviewed)
		c.Assert(reviewed, check.DeepEquals, theirs, check.Commentf("%T", tc.theirs))
	}
}

// args reads the arguments of a function as they are in a Blueprint.
func args(c *check.C, text string) map[string]any {
	m := map[string]any{}
	c.Assert(yaml.Unmarshal([]byte(text), &m), check.IsNil)
	return m
}

func specOf(op kandojob.Operation, stream Stream, m map[string]any) Spec {
	return Spec{Operation: op, Stream: stream, Container: m["container"], Pod: m["pod"], KandoResources: m["kandoResources"]}
}

func (s *SpecSuite) TestValidateKopia(c *check.C) {
	for op, tc := range map[kandojob.Operation]struct{ good, bad, message string }{
		kandojob.OperationBackup:  {"{repositoryPath: '{{ .X }}'}", "{snapshot: a}", "kopia.snapshot isn't an argument.*"},
		kandojob.OperationRestore: {"{snapshot: '{{ .X }}'}", "{repositoryPath: a}", "kopia.snapshot is required"},
		kandojob.OperationDelete:  {"{snapshot: a}", "{other: a}", ".*other.*"},
	} {
		c.Assert(ValidateKopia(op, args(c, tc.good)), check.IsNil)
		c.Assert(ValidateKopia(op, args(c, tc.bad)), check.ErrorMatches, tc.message)
	}
}

const goodSpec = `
container:
  image: postgres:17
  command: [pg_dump]
  args: ["--format=custom", "$HOME $(X)"]
  workingDir: /tmp
  env:
  - {name: PGHOST, value: db}
  - {name: PGPASSWORD, valueFrom: {secretKeyRef: {name: db, key: password}}}
  - {name: NODE, valueFrom: {fieldRef: {fieldPath: spec.nodeName}}}
  volumeMounts:
  - {name: login, mountPath: /etc/login, readOnly: true}
  resources: {requests: {cpu: 500m}}
  securityContext:
    runAsUser: 999
    runAsNonRoot: true
    allowPrivilegeEscalation: false
    capabilities: {drop: [ALL]}
    seccompProfile: {type: RuntimeDefault}
pod:
  nodeSelector: {workload: backup}
  tolerations: [{key: a, operator: Exists}]
  volumes:
  - {name: login, secret: {secretName: db}}
  - {name: scratch, emptyDir: {sizeLimit: 1Gi}}
kandoResources: {limits: {memory: 1Gi}}
`

func (s *SpecSuite) TestGoodSpec(c *check.C) {
	c.Assert(specOf(kandojob.OperationBackup, StreamStdout, args(c, goodSpec)).Validate(), check.IsNil)
	c.Assert(specOf(kandojob.OperationRestore, StreamStdin, args(c, goodSpec)).Validate(), check.IsNil)
	c.Assert(specOf(kandojob.OperationRestore, "{{ .Options.stream }}", args(c, goodSpec)).Validate(), check.IsNil)
}

func (s *SpecSuite) TestTemplatesCanStandForAnyValue(c *check.C) {
	m := args(c, `
container:
  image: "{{ .Options.image }}"
  command: [sh]
  workingDir: "{{ .Options.dir }}"
  volumeMounts: [{name: "{{ .Options.x }}", mountPath: "{{ .Options.x }}"}]
  resources: {limits: {memory: "{{ .Options.memory }}"}}
  securityContext: {runAsUser: "{{ .Options.user }}"}
pod:
  volumes: [{name: tmp, emptyDir: {sizeLimit: "{{ .Options.size }}"}}]
`)
	spec := specOf(kandojob.OperationBackup, StreamStdout, m)
	c.Assert(spec.Validate(), check.IsNil)
	c.Assert(spec.CheckRaw(), check.IsNil)
	c.Assert(m["container"].(map[string]any)["image"], check.Equals, "{{ .Options.image }}")
}

func (s *SpecSuite) TestCheckRaw(c *check.C) {
	for text, want := range map[string]string{
		`{container: {image: a, command: [sh, -c, "echo {{ .Time }}"]}}`: ".*container.command can't contain templates.*",
		`{container: {image: a, args: ["{{ .Time }}"]}}`:                 ".*container.args can't contain templates.*",
		`{container: {command: [sh]}}`:                                   ".*container.image is required.*",
		`{}`:                                                             ".*container.image is required.*",
	} {
		c.Assert(specOf(kandojob.OperationBackup, StreamStdout, args(c, text)).CheckRaw(), check.ErrorMatches, want)
	}
	bad := Spec{Container: map[any]any{"image": "a", "command": func() {}}}
	c.Assert(bad.CheckRaw(), check.NotNil)
	c.Assert(bad.Validate(), check.NotNil)
}

func (s *SpecSuite) TestRejected(c *check.C) {
	for _, tc := range []struct{ text, want string }{
		{`{container: {command: [a], privileged: true}}`, `.*container has a field that isn't supported: unknown field "privileged".*`},
		{`{container: {command: [a], Image: b}}`, `.*unknown field "Image".*`},
		{`{container: {command: [a], env: [{name: A, valueFrom: {fileKeyRef: {key: a}}}]}}`, `.*fileKeyRef.*`},
		{`{container: {command: a}}`, ".*container isn't valid.*"},
		{`{container: {}}`, ".*container.command is required.*"},
		{`{container: {command: [a], env: [{name: KANISTER_DATA_SOCKET, value: b}]}}`, ".*can't set KANISTER_DATA_SOCKET.*"},
		{`{container: {command: [a], env: [{name: A, value: b, valueFrom: {fieldRef: {fieldPath: c}}}]}}`, ".*sets A twice.*"},
		{`{container: {command: [a], volumeMounts: [{name: a, mountPath: /kanister/}]}}`, ".*volumeMounts can't use /kanister/.*"},
		{`{container: {command: [a], volumeMounts: [{name: a, mountPath: /kanister/x}]}}`, ".*volumeMounts can't use.*"},
		{`{container: {command: [a], volumeMounts: [{name: a, mountPath: /}]}}`, ".*volumeMounts can't use.*"},
		{`{container: {command: [a], volumeMounts: [{name: a, mountPath: /x/../kanister-tools}]}}`, ".*volumeMounts can't use.*"},
		{`{container: {command: [a], volumeMounts: [{name: kanister-credentials, mountPath: /x}]}}`, ".*belongs to Kanister.*"},
		{`{container: {command: [a], volumeMounts: [{name: a, mountPath: /x, mountPropagation: Bidirectional}]}}`, ".*mountPropagation.*"},
		{`{container: {command: [a], securityContext: {runAsUser: 0}}}`, ".*root user.*"},
		{`{container: {command: [a], securityContext: {runAsGroup: 0}}}`, ".*root user.*"},
		{`{container: {command: [a], securityContext: {allowPrivilegeEscalation: true}}}`, ".*not change them.*"},
		{`{container: {command: [a], securityContext: {runAsNonRoot: false}}}`, ".*not change them.*"},
		{`{container: {command: [a], securityContext: {capabilities: {drop: [ALL], add: [NET_RAW]}}}}`, ".*not change them.*"},
		{`{container: {command: [a], securityContext: {seccompProfile: {type: Unconfined}}}}`, ".*not change them.*"},
		{`{container: {command: [a]}, pod: {hostNetwork: true}}`, `.*pod has a field that isn't supported: unknown field "hostNetwork".*`},
		{`{container: {command: [a]}, pod: {serviceAccountName: x}}`, `.*serviceAccountName.*`},
		{`{container: {command: [a]}, pod: {volumes: [{name: a, hostPath: {path: /}}]}}`, `.*hostPath.*`},
		{`{container: {command: [a]}, pod: {volumes: [{name: a}]}}`, `.*exactly one of.*`},
		{`{container: {command: [a]}, pod: {volumes: [{name: a, emptyDir: {}}]}}`, `.*needs a sizeLimit.*`},
		{`{container: {command: [a]}, pod: {volumes: [{name: a, emptyDir: {sizeLimit: 1}, configMap: {name: b}}]}}`, `.*exactly one of.*`},
		{`{container: {command: [a]}, pod: {volumes: [{name: kanister-x, configMap: {name: b}}]}}`, `.*uses that prefix.*`},
		{`{container: {command: [a]}, kandoResources: {claims: []}}`, `.*kandoResources has a field.*`},
	} {
		err := specOf(kandojob.OperationBackup, StreamStdout, args(c, tc.text)).Validate()
		c.Assert(err, check.ErrorMatches, "(?s)"+tc.want, check.Commentf(tc.text))
	}
}

func (s *SpecSuite) TestStream(c *check.C) {
	m := args(c, `{container: {image: a}}`)
	c.Assert(specOf(kandojob.OperationBackup, StreamSocket, m).Validate(), check.IsNil)
	m = args(c, `{container: {image: a, command: [b]}}`)
	c.Assert(specOf(kandojob.OperationBackup, StreamStdin, m).Validate(), check.ErrorMatches, "(?s).*stream must be stdout or socket.*")
	c.Assert(specOf(kandojob.OperationRestore, StreamStdout, m).Validate(), check.ErrorMatches, "(?s).*stream must be stdin or socket.*")
}

func (s *SpecSuite) TestRenderedMaps(c *check.C) {
	// Rendering turns the keys of nested maps into any.
	var container Container
	err := decode("container", map[any]any{"image": "a", "env": []any{map[any]any{"name": "A", "value": "b"}}}, &container)
	c.Assert(err, check.IsNil)
	c.Assert(container.Env, check.DeepEquals, []EnvVar{{Name: "A", Value: "b"}})
}
