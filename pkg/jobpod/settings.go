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

// Package jobpod runs the job pods of functions such as StreamBackup. It checks
// and builds a pod from the arguments of a Blueprint, gives it copies of the
// Secrets and ConfigMaps it needs, waits for it, and cleans up.
package jobpod

import (
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/kanisterio/errkit"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/kanisterio/kanister/pkg/consts"
)

const (
	// SettingsFileEnv is the environment variable with the path of the file that
	// holds the Settings.
	SettingsFileEnv = "KANISTER_JOB_SETTINGS_FILE"

	defaultTimeout        = 24 * time.Hour
	defaultFailedPodTTL   = time.Hour
	defaultFailedPodsKept = 1
)

// PipeDelivery says how the kando-pipe program gets into the backup container.
type PipeDelivery string

const (
	// PipeDeliveryInitContainer copies the program with an init container.
	PipeDeliveryInitContainer PipeDelivery = "initContainer"
	// PipeDeliveryAuto mounts the kando image as a volume where the Kubernetes
	// version supports that, and uses the init container elsewhere.
	PipeDeliveryAuto PipeDelivery = "auto"
)

// Settings is what an admin decides about job pods. They are read from a file
// that the Helm chart creates.
type Settings struct {
	// Namespace is the backup namespace. Without it, jobs can only run in the
	// namespace of the app.
	Namespace string `json:"namespace,omitempty"`
	// DefaultTimeout applies to phases without a timeout.
	DefaultTimeout metav1.Duration `json:"defaultTimeout,omitempty"`
	// Kando is the image and the resources of the kando container.
	Kando KandoSettings `json:"kando,omitempty"`
	// MaxResources limits what any container may request or use.
	MaxResources corev1.ResourceList `json:"maxResources,omitempty"`
	// AllowedImages lists the images that Blueprints may use. A `*` stands for
	// any characters. An empty list allows all images.
	AllowedImages []string `json:"allowedImages,omitempty"`
	// AllowedPriorityClasses lists the priority classes that Blueprints and
	// ActionSets may use.
	AllowedPriorityClasses []string `json:"allowedPriorityClasses,omitempty"`
	// Defaults apply where a Blueprint doesn't say anything else.
	Defaults Defaults `json:"defaults,omitempty"`
	// Pod has the fields that only an admin can set.
	Pod AdminPodSettings `json:"pod,omitempty"`
	// PipeDelivery is PipeDeliveryInitContainer by default.
	PipeDelivery PipeDelivery `json:"pipeDelivery,omitempty"`
	// FailedPods says how long failed pods are kept.
	FailedPods FailedPodSettings `json:"failedPods,omitempty"`
	// AppEvents turns events in the namespace of the app on or off. They are
	// on by default.
	AppEvents *bool `json:"appEvents,omitempty"`
	// FileBackups turns on BackupVolume and RestoreVolume.
	FileBackups bool `json:"fileBackups,omitempty"`
}

// KandoSettings are the settings of the kando container.
type KandoSettings struct {
	Image           string            `json:"image,omitempty"`
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`
	Resources       Resources         `json:"resources,omitempty"`
}

// Defaults are values for the fields that a Blueprint can also set. The image,
// the command and its inputs aren't among them.
type Defaults struct {
	Container DefaultContainer `json:"container,omitempty"`
	Pod       DefaultPod       `json:"pod,omitempty"`
}

// DefaultContainer has defaults for the container with the user's command.
type DefaultContainer struct {
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`
	Resources       Resources         `json:"resources,omitempty"`
	SecurityContext *SecurityContext  `json:"securityContext,omitempty"`
}

// DefaultPod has defaults for the pod.
type DefaultPod struct {
	Scheduling       `json:",inline"`
	RuntimeClassName *string                       `json:"runtimeClassName,omitempty"`
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
}

// AdminPodSettings are the fields of a PodSpec that only an admin can set.
type AdminPodSettings struct {
	DNSPolicy     corev1.DNSPolicy     `json:"dnsPolicy,omitempty"`
	DNSConfig     *corev1.PodDNSConfig `json:"dnsConfig,omitempty"`
	HostAliases   []corev1.HostAlias   `json:"hostAliases,omitempty"`
	SchedulerName string               `json:"schedulerName,omitempty"`
	HostUsers     *bool                `json:"hostUsers,omitempty"`
}

// FailedPodPolicy says which failed pods are kept.
type FailedPodPolicy string

const (
	// FailedPodsForTime keeps every failed pod for a time.
	FailedPodsForTime FailedPodPolicy = "ttl"
	// FailedPodsLast keeps the last failed pods of each app and action.
	FailedPodsLast FailedPodPolicy = "keepLast"
)

// FailedPodSettings say how long failed pods are kept, so that their logs can be
// read.
type FailedPodSettings struct {
	Policy FailedPodPolicy `json:"policy,omitempty"`
	// TTL is used by FailedPodsForTime.
	TTL *metav1.Duration `json:"ttl,omitempty"`
	// Keep is used by FailedPodsLast.
	Keep *int `json:"keep,omitempty"`
}

// LoadSettings reads the settings. It is called for every run, so that a change
// doesn't need a restart.
func LoadSettings() (*Settings, error) {
	path := os.Getenv(SettingsFileEnv)
	if path == "" {
		return ParseSettings(nil)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errkit.Wrap(err, "Failed to read the settings for job pods")
	}
	return ParseSettings(data)
}

// ParseSettings reads settings from YAML and fills in the defaults.
func ParseSettings(data []byte) (*Settings, error) {
	s := &Settings{}
	if err := yaml.UnmarshalStrict(data, s); err != nil {
		return nil, errkit.Wrap(err, "The settings for job pods aren't valid")
	}
	if s.DefaultTimeout.Duration == 0 {
		s.DefaultTimeout.Duration = defaultTimeout
	}
	if s.Kando.Image == "" {
		s.Kando.Image = consts.KandoImage
	}
	if s.PipeDelivery == "" {
		s.PipeDelivery = PipeDeliveryInitContainer
	}
	if s.FailedPods.Policy == "" {
		s.FailedPods.Policy = FailedPodsForTime
	}
	if s.FailedPods.TTL == nil {
		s.FailedPods.TTL = &metav1.Duration{Duration: defaultFailedPodTTL}
	}
	if s.FailedPods.Keep == nil {
		keep := defaultFailedPodsKept
		s.FailedPods.Keep = &keep
	}
	return s, s.validate()
}

func (s *Settings) validate() error {
	var errs []error
	check := func(ok bool, message string) {
		if !ok {
			errs = append(errs, errkit.New("The settings for job pods aren't valid: "+message))
		}
	}
	check(s.DefaultTimeout.Duration >= time.Second, "defaultTimeout must be at least a second")
	check(s.PipeDelivery == PipeDeliveryInitContainer || s.PipeDelivery == PipeDeliveryAuto, "pipeDelivery must be initContainer or auto")
	check(s.FailedPods.Policy == FailedPodsForTime || s.FailedPods.Policy == FailedPodsLast, "failedPods.policy must be ttl or keepLast")
	check(s.FailedPods.TTL.Duration >= 0, "failedPods.ttl can't be negative")
	check(*s.FailedPods.Keep >= 0, "failedPods.keep can't be negative")
	if err := s.Defaults.Container.SecurityContext.validate(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// AppEventsEnabled returns whether failures are reported in the app's namespace.
func (s *Settings) AppEventsEnabled() bool {
	return s.AppEvents == nil || *s.AppEvents
}

// imageAllowed returns whether an admin allows an image. Images are compared
// both as written and with their full name, such as docker.io/library/postgres:17.
func (s *Settings) imageAllowed(image string) bool {
	if len(s.AllowedImages) == 0 {
		return true
	}
	names := []string{image}
	if named, err := reference.ParseNormalizedNamed(image); err == nil {
		names = append(names, named.String(), reference.TagNameOnly(named).String())
	}
	return slices.ContainsFunc(s.AllowedImages, func(pattern string) bool {
		return slices.ContainsFunc(names, func(name string) bool {
			return matchPattern(pattern, name)
		})
	})
}

// matchPattern matches a name against a pattern in which each `*` stands for any
// characters.
func matchPattern(pattern, name string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == name
	}
	rest, ok := strings.CutPrefix(name, parts[0])
	if !ok {
		return false
	}
	last := parts[len(parts)-1]
	for _, part := range parts[1 : len(parts)-1] {
		_, after, ok := strings.Cut(rest, part)
		if !ok {
			return false
		}
		rest = after
	}
	return strings.HasSuffix(rest, last)
}
