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
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/kanisterio/errkit"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	kjson "sigs.k8s.io/json"
)

// The types in this file are the reviewed subset of the Kubernetes Container and
// PodSpec that a Blueprint can use. Field names and types are those of
// Kubernetes. Fields that aren't here are rejected, so a field that a later
// Kubernetes version adds needs a review before it can be used.
// TestReviewedFields fails if there is one.

// Container is the container with the user's command.
type Container struct {
	Image           string            `json:"image,omitempty"`
	Command         []string          `json:"command,omitempty"`
	Args            []string          `json:"args,omitempty"`
	Env             []EnvVar          `json:"env,omitempty"`
	EnvFrom         []EnvFromSource   `json:"envFrom,omitempty"`
	VolumeMounts    []VolumeMount     `json:"volumeMounts,omitempty"`
	WorkingDir      string            `json:"workingDir,omitempty"`
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`
	Resources       Resources         `json:"resources,omitempty"`
	SecurityContext *SecurityContext  `json:"securityContext,omitempty"`
}

// EnvVar is one environment variable.
type EnvVar struct {
	Name      string        `json:"name"`
	Value     string        `json:"value,omitempty"`
	ValueFrom *EnvVarSource `json:"valueFrom,omitempty"`
}

// EnvVarSource is where the value of a variable comes from. FileKeyRef isn't
// supported, because it needs a file that another container writes.
type EnvVarSource struct {
	SecretKeyRef     *corev1.SecretKeySelector     `json:"secretKeyRef,omitempty"`
	ConfigMapKeyRef  *corev1.ConfigMapKeySelector  `json:"configMapKeyRef,omitempty"`
	FieldRef         *corev1.ObjectFieldSelector   `json:"fieldRef,omitempty"`
	ResourceFieldRef *corev1.ResourceFieldSelector `json:"resourceFieldRef,omitempty"`
}

// EnvFromSource is a Secret or ConfigMap whose keys become variables.
type EnvFromSource struct {
	Prefix       string                     `json:"prefix,omitempty"`
	SecretRef    *corev1.SecretEnvSource    `json:"secretRef,omitempty"`
	ConfigMapRef *corev1.ConfigMapEnvSource `json:"configMapRef,omitempty"`
}

// VolumeMount leaves out mountPropagation and subPathExpr.
type VolumeMount struct {
	Name              string                        `json:"name"`
	MountPath         string                        `json:"mountPath"`
	SubPath           string                        `json:"subPath,omitempty"`
	ReadOnly          bool                          `json:"readOnly,omitempty"`
	RecursiveReadOnly *corev1.RecursiveReadOnlyMode `json:"recursiveReadOnly,omitempty"`
}

// Resources leaves out claims.
type Resources struct {
	Requests corev1.ResourceList `json:"requests,omitempty"`
	Limits   corev1.ResourceList `json:"limits,omitempty"`
}

// SecurityContext has the user and group. The last four fields can only repeat
// what Kanister sets.
type SecurityContext struct {
	RunAsUser                *int64                 `json:"runAsUser,omitempty"`
	RunAsGroup               *int64                 `json:"runAsGroup,omitempty"`
	ReadOnlyRootFilesystem   *bool                  `json:"readOnlyRootFilesystem,omitempty"`
	AllowPrivilegeEscalation *bool                  `json:"allowPrivilegeEscalation,omitempty"`
	RunAsNonRoot             *bool                  `json:"runAsNonRoot,omitempty"`
	Capabilities             *corev1.Capabilities   `json:"capabilities,omitempty"`
	SeccompProfile           *corev1.SeccompProfile `json:"seccompProfile,omitempty"`
}

// Scheduling is what an ActionSet can also change for one run.
type Scheduling struct {
	NodeSelector              map[string]string                 `json:"nodeSelector,omitempty"`
	Affinity                  *corev1.Affinity                  `json:"affinity,omitempty"`
	Tolerations               []corev1.Toleration               `json:"tolerations,omitempty"`
	TopologySpreadConstraints []corev1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`
	PriorityClassName         string                            `json:"priorityClassName,omitempty"`
}

// Pod has the settings of the whole pod.
type Pod struct {
	Scheduling       `json:",inline"`
	RuntimeClassName *string                       `json:"runtimeClassName,omitempty"`
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
	Volumes          []Volume                      `json:"volumes,omitempty"`
}

// Volume is an input or scratch space.
type Volume struct {
	Name      string                        `json:"name"`
	Secret    *corev1.SecretVolumeSource    `json:"secret,omitempty"`
	ConfigMap *corev1.ConfigMapVolumeSource `json:"configMap,omitempty"`
	EmptyDir  *corev1.EmptyDirVolumeSource  `json:"emptyDir,omitempty"`
}

// Override is what an ActionSet can change for one run.
type Override struct {
	Scheduling `json:",inline"`
	Containers []ContainerOverride `json:"containers,omitempty"`
}

// ContainerOverride changes the resources of one container.
type ContainerOverride struct {
	Name      string    `json:"name"`
	Resources Resources `json:"resources,omitempty"`
}

// decode reads an argument of a function into one of the types above, and rejects
// fields that the type doesn't have.
func decode(name string, arg, target any) error {
	data, err := json.Marshal(stringKeys(arg))
	if err != nil {
		return errkit.Wrap(err, "The argument isn't valid", "argument", name)
	}
	strict, err := kjson.UnmarshalStrict(data, target)
	if err != nil {
		return errkit.New(fmt.Sprintf("%s isn't valid: %s", name, err.Error()))
	}
	errs := make([]error, 0, len(strict))
	for _, e := range strict {
		errs = append(errs, errkit.New(fmt.Sprintf("%s has a field that isn't supported: %s", name, e.Error())))
	}
	return errors.Join(errs...)
}

// stringKeys converts the maps that rendering produces, which JSON can't encode.
func stringKeys(v any) any {
	switch v := v.(type) {
	case map[any]any:
		m := make(map[string]any, len(v))
		for key, value := range v {
			m[fmt.Sprint(key)] = stringKeys(value)
		}
		return m
	case map[string]any:
		m := make(map[string]any, len(v))
		for key, value := range v {
			m[key] = stringKeys(value)
		}
		return m
	case []any:
		l := make([]any, len(v))
		for i := range v {
			l[i] = stringKeys(v[i])
		}
		return l
	default:
		return v
	}
}

// templateStart begins a Go template.
const templateStart = "{{"

// IsTemplate returns whether a value is only known once it is rendered.
func IsTemplate(s string) bool { return strings.Contains(s, templateStart) }

// withoutTemplates replaces values that are templates with null, which any field
// accepts. It lets a Blueprint be checked before its values are known.
func withoutTemplates(v any) any {
	switch v := stringKeys(v).(type) {
	case string:
		if IsTemplate(v) {
			return nil
		}
		return v
	case map[string]any:
		for key, value := range v {
			v[key] = withoutTemplates(value)
			if key == "sizeLimit" && value != nil && v[key] == nil {
				// The value is checked at run time. Here, only a missing one
				// is a mistake.
				v[key] = "1"
			}
		}
		return v
	case []any:
		for i := range v {
			v[i] = withoutTemplates(v[i])
		}
		return v
	default:
		return v
	}
}

// checkRawContainer checks what rendering would hide. It rejects templates in the
// command, where a value could be taken for code.
func checkRawContainer(container any) error {
	fields, _ := stringKeys(container).(map[string]any)
	if fields["image"] == nil {
		return errkit.New("container.image is required")
	}
	for _, name := range []string{"command", "args"} {
		data, err := json.Marshal(fields[name])
		if err != nil {
			return errkit.Wrap(err, "The argument isn't valid", "argument", "container."+name)
		}
		if IsTemplate(string(data)) {
			return errkit.New(fmt.Sprintf("container.%s can't contain templates: use an environment variable for the value", name))
		}
	}
	return nil
}

func (c *SecurityContext) validate() error {
	if c == nil {
		return nil
	}
	isRoot := func(id *int64) bool { return id != nil && *id == 0 }
	switch {
	case isRoot(c.RunAsUser), isRoot(c.RunAsGroup):
		return errkit.New("securityContext can't select the root user or group")
	case c.AllowPrivilegeEscalation != nil && *c.AllowPrivilegeEscalation,
		c.RunAsNonRoot != nil && !*c.RunAsNonRoot,
		c.Capabilities != nil && (len(c.Capabilities.Add) > 0 || !slices.Equal(c.Capabilities.Drop, []corev1.Capability{"ALL"})),
		c.SeccompProfile != nil && c.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault:
		return errkit.New("securityContext can repeat the settings that Kanister applies, but not change them")
	}
	return nil
}

func (c *Container) validate() error {
	var errs []error
	fail := func(format string, args ...any) {
		errs = append(errs, errkit.New(fmt.Sprintf(format, args...)))
	}
	for _, e := range c.Env {
		if strings.HasPrefix(e.Name, reservedEnvPrefix) {
			fail("container.env can't set %s, because Kanister uses that name", e.Name)
		}
		if e.Value != "" && e.ValueFrom != nil {
			fail("container.env sets %s twice", e.Name)
		}
	}
	for _, m := range c.VolumeMounts {
		if strings.HasPrefix(m.Name, reservedNamePrefix) {
			fail("container.volumeMounts can't use the volume %s, because it belongs to Kanister", m.Name)
		}
		if m.MountPath == "" {
			continue // It is a template, or Kubernetes rejects it.
		}
		if overlaps(m.MountPath, sharedPath) || overlaps(m.MountPath, toolsPath) {
			fail("container.volumeMounts can't use %s, because Kanister uses that path", m.MountPath)
		}
	}
	return errors.Join(append(errs, c.SecurityContext.validate())...)
}

// overlaps returns whether one path is inside the other.
func overlaps(a, b string) bool {
	inside := func(p, dir string) bool {
		return p == dir || dir == "/" || strings.HasPrefix(p, dir+"/")
	}
	a, b = path.Clean("/"+a), path.Clean("/"+b)
	return inside(a, b) || inside(b, a)
}

func (p *Pod) validate() error {
	var errs []error
	fail := func(format string, args ...any) {
		errs = append(errs, errkit.New(fmt.Sprintf(format, args...)))
	}
	for _, v := range p.Volumes {
		if strings.HasPrefix(v.Name, reservedNamePrefix) {
			fail("pod.volumes can't use the name %s, because Kanister uses that prefix", v.Name)
		}
		sources := 0
		if v.Secret != nil {
			sources++
		}
		if v.ConfigMap != nil {
			sources++
		}
		if v.EmptyDir != nil {
			sources++
			if v.EmptyDir.SizeLimit == nil || v.EmptyDir.SizeLimit.Cmp(resource.Quantity{}) <= 0 {
				fail("the emptyDir volume %s needs a sizeLimit", v.Name)
			}
		}
		if sources != 1 {
			fail("the volume %s must have exactly one of secret, configMap and emptyDir", v.Name)
		}
	}
	return errors.Join(errs...)
}
