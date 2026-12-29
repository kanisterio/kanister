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
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kanisterio/errkit"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/strategicpatch"

	"github.com/kanisterio/kanister/pkg/datasocket"
	"github.com/kanisterio/kanister/pkg/kandojob"
	"github.com/kanisterio/kanister/pkg/kandopipe"
)

// Stream says how the user's command exchanges the backup with kando.
type Stream string

const (
	// StreamStdout reads the backup from the output of the command.
	StreamStdout Stream = "stdout"
	// StreamStdin gives the backup to the command as its input.
	StreamStdin Stream = "stdin"
	// StreamSocket leaves it to the command to use the socket.
	StreamSocket Stream = "socket"
)

const (
	kandoContainer   = "kando"
	installContainer = "copy-kando-pipe"

	// reservedNamePrefix is the prefix of the volumes that Kanister adds.
	reservedNamePrefix = "kanister-"
	// reservedEnvPrefix is the prefix of the variables that Kanister sets.
	reservedEnvPrefix = "KANISTER_"

	sharedVolume      = reservedNamePrefix + "shared"
	stateVolume       = reservedNamePrefix + "state"
	configVolume      = reservedNamePrefix + "job"
	credentialsVolume = reservedNamePrefix + "credentials"
	toolsVolume       = reservedNamePrefix + "tools"
	cacheVolume       = reservedNamePrefix + "cache"

	// sharedPath is the only folder that both containers see. It holds the
	// socket and, unless the kando image is mounted, kando-pipe.
	sharedPath      = "/kanister"
	toolsPath       = "/kanister-tools"
	configPath      = "/etc/kanister/job"
	credentialsPath = "/etc/kanister/credentials"
	statePath       = "/var/lib/kanister"
	cachePath       = "/var/cache/kanister"
	socketPath      = sharedPath + "/data.sock"

	// kandoUser and sharedGroup have no meaning outside the pod. The group
	// lets both containers use the socket, whatever user the image needs.
	kandoUser   = 65532
	sharedGroup = 65532

	// terminationGracePeriod gives the command time to close its connections,
	// and kando time to remove an unfinished upload.
	terminationGracePeriod = 60
	// startupChecks is how many seconds kando may take to start.
	startupChecks = 60
)

// The sizes of the volumes that Kanister adds. They hold kando-pipe, a socket
// and an empty file.
var (
	sharedSize = resource.MustParse("64Mi")
	stateSize  = resource.MustParse("1Mi")
	// cacheSize is more than Kopia uses, because Kubernetes evicts a pod that
	// goes over it.
	cacheSize = resource.MustParse("5Gi")
)

// layer is what one level, such as the Blueprint, says about the pod. It has the
// form of a PodSpec, so that layers can be merged.
type layer struct {
	Pod            `json:",inline"`
	InitContainers []layerContainer `json:"initContainers,omitempty"`
	Containers     []layerContainer `json:"containers,omitempty"`
}

type layerContainer struct {
	Name      string `json:"name"`
	Container `json:",inline"`
}

// Spec is what a Blueprint says about a job pod, as it is in the arguments of the
// function.
type Spec struct {
	// Operation is also the name of the container with the user's command.
	Operation      kandojob.Operation
	Stream         Stream
	Container      any
	Pod            any
	KandoResources any
	// Kopia says that the backup is a snapshot. ValidateKopia describes it.
	Kopia any
	// Volume is for the operations with a volume. ValidateVolume describes it.
	Volume any
}

// kandoOnly says that an operation needs no command, and so no user image.
func kandoOnly(op kandojob.Operation) bool {
	return !op.UsesStream()
}

// mainContainer returns the name of the container that decides when a pod ends.
func mainContainer(op kandojob.Operation) string {
	if kandoOnly(op) {
		return kandoContainer
	}
	return string(op)
}

// parsedSpec is a Spec that was checked on its own.
type parsedSpec struct {
	Spec
	container      Container
	pod            Pod
	kandoResources Resources
}

// Validate checks a Spec whose values can still be templates.
func (s Spec) Validate() error {
	s.Container = withoutTemplates(s.Container)
	s.Pod = withoutTemplates(s.Pod)
	s.KandoResources = withoutTemplates(s.KandoResources)
	if IsTemplate(string(s.Stream)) {
		s.Stream = StreamSocket // It has the fewest rules.
	}
	_, err := s.parse()
	return err
}

// CheckRaw checks what can only be seen before the arguments are rendered.
func (s Spec) CheckRaw() error {
	return checkRawContainer(s.Container)
}

func (s Spec) parse() (*parsedSpec, error) {
	p := &parsedSpec{Spec: s}
	err := errors.Join(
		decode("container", s.Container, &p.container),
		decode("pod", s.Pod, &p.pod),
		decode("kandoResources", s.KandoResources, &p.kandoResources),
	)
	if err != nil || kandoOnly(s.Operation) {
		return p, err
	}
	streams := []Stream{StreamStdout, StreamSocket}
	if s.Operation == kandojob.OperationRestore {
		streams = []Stream{StreamStdin, StreamSocket}
	}
	if !slices.Contains(streams, s.Stream) {
		err = errkit.New(fmt.Sprintf("stream must be %s or %s", streams[0], streams[1]))
	}
	if s.Stream != StreamSocket && len(p.container.Command) == 0 {
		err = errors.Join(err, errkit.New(fmt.Sprintf("container.command is required if stream is %s", s.Stream)))
	}
	return p, errors.Join(err, p.container.validate(), p.pod.validate())
}

// merge combines the settings of the admin, the Blueprint and the ActionSet.
// Later ones win.
func (p *parsedSpec) merge(settings *Settings, override map[string]any) (*corev1.PodSpec, error) {
	name := string(p.Operation)
	o, err := parseOverride(override)
	if err != nil {
		return nil, err
	}
	actionSet := layer{Pod: Pod{Scheduling: o.Scheduling}}
	for _, c := range o.Containers {
		lc := layerContainer{Name: c.Name, Container: Container{Resources: c.Resources}}
		switch c.Name {
		case kandoContainer:
			actionSet.InitContainers = append(actionSet.InitContainers, lc)
		case name:
			actionSet.Containers = append(actionSet.Containers, lc)
		}
	}
	d := settings.Defaults
	layers := []layer{
		{
			Pod: Pod{Scheduling: d.Pod.Scheduling, RuntimeClassName: d.Pod.RuntimeClassName, ImagePullSecrets: d.Pod.ImagePullSecrets},
			Containers: []layerContainer{{Name: name, Container: Container{
				ImagePullPolicy: d.Container.ImagePullPolicy,
				Resources:       d.Container.Resources,
				SecurityContext: d.Container.SecurityContext,
			}}},
			InitContainers: []layerContainer{{Name: kandoContainer, Container: Container{Resources: settings.Kando.Resources}}},
		},
		{
			Pod:            p.pod,
			Containers:     []layerContainer{{Name: name, Container: p.container}},
			InitContainers: []layerContainer{{Name: kandoContainer, Container: Container{Resources: p.kandoResources}}},
		},
		actionSet,
	}
	merged := []byte("{}")
	for _, l := range layers {
		if kandoOnly(p.Operation) {
			l.Containers = nil
		}
		patch, err := json.Marshal(l)
		if err != nil {
			return nil, errkit.Wrap(err, "Failed to merge the settings of the pod")
		}
		if merged, err = strategicpatch.StrategicMergePatch(merged, patch, corev1.PodSpec{}); err != nil {
			return nil, errkit.Wrap(err, "Failed to merge the settings of the pod")
		}
	}
	spec := &corev1.PodSpec{}
	return spec, errkit.Wrap(json.Unmarshal(merged, spec), "Failed to merge the settings of the pod")
}

// parseOverride reads the podOverride of an ActionSet, which can only change
// scheduling and resources.
func parseOverride(override map[string]any) (*Override, error) {
	o := &Override{}
	if len(override) == 0 {
		return o, nil
	}
	if err := decode("podOverride", override, o); err != nil {
		return nil, err
	}
	// The override is for all phases of the action, so it can name containers
	// that this pod doesn't have.
	known := []string{kandoContainer, string(kandojob.OperationBackup), string(kandojob.OperationRestore)}
	for _, c := range o.Containers {
		if !slices.Contains(known, c.Name) {
			return nil, errkit.New(fmt.Sprintf("podOverride can't change the container %q, only %s", c.Name, strings.Join(known, ", ")))
		}
	}
	return o, nil
}

// checkLimits applies the limits of the admin to the merged pod. Harmless parts
// can add up to something that isn't allowed, so this has to come last.
func checkLimits(settings *Settings, spec *corev1.PodSpec) error {
	var errs []error
	fail := func(format string, args ...any) {
		errs = append(errs, errkit.New(fmt.Sprintf(format, args...)))
	}
	for i := range spec.Containers {
		if image := spec.Containers[i].Image; image == "" {
			fail("container.image is required")
		} else if !settings.imageAllowed(image) {
			fail("the image %s isn't on the list of approved images", image)
		}
	}
	if class := spec.PriorityClassName; class != "" && class != settings.Defaults.Pod.PriorityClassName && !slices.Contains(settings.AllowedPriorityClasses, class) {
		fail("the priority class %s isn't allowed", class)
	}
	for _, containers := range [][]corev1.Container{spec.Containers, spec.InitContainers} {
		for i := range containers {
			if err := limitResources(settings.MaxResources, &containers[i]); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// limitResources makes sure that a container has a limit for everything that the
// admin limits.
func limitResources(maximum corev1.ResourceList, c *corev1.Container) error {
	for _, name := range slices.Sorted(maps.Keys(maximum)) {
		most := maximum[name]
		for _, list := range []corev1.ResourceList{c.Resources.Requests, c.Resources.Limits} {
			if q, ok := list[name]; ok && q.Cmp(most) > 0 {
				return errkit.New(fmt.Sprintf("the container %s asks for more %s (%s) than the maximum (%s)", c.Name, name, q.String(), most.String()))
			}
		}
		if _, ok := c.Resources.Limits[name]; ok {
			continue
		}
		if c.Resources.Limits == nil {
			c.Resources.Limits = corev1.ResourceList{}
		}
		c.Resources.Limits[name] = most
		// Kubernetes would otherwise reserve as much as the limit.
		if _, ok := c.Resources.Requests[name]; !ok {
			if c.Resources.Requests == nil {
				c.Resources.Requests = corev1.ResourceList{}
			}
			c.Resources.Requests[name] = resource.Quantity{}
		}
	}
	return nil
}

// podOptions is everything else that goes into a pod.
type podOptions struct {
	name, namespace string
	labels          map[string]string
	annotations     map[string]string
	timeout         time.Duration
	// mountTools says that kando-pipe comes from an image volume.
	mountTools bool
	// cache says that kando needs space for the files of Kopia.
	cache bool
	// volume is the claim with the files, if there is one.
	volume *podVolume
}

// podVolume is a volume that only kando mounts. The Blueprint can't choose a claim
// for the pod itself.
type podVolume struct {
	claim       string
	readOnly    bool
	user, group int64
}

// complete adds everything that Kanister decides to a merged pod.
func (p *parsedSpec) complete(settings *Settings, spec *corev1.PodSpec, o podOptions) *corev1.Pod {
	spec.Volumes = append(spec.Volumes,
		emptyDir(sharedVolume, sharedSize),
		emptyDir(stateVolume, stateSize),
		corev1.Volume{Name: configVolume, VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: configName(o.name)},
		}}},
		corev1.Volume{Name: credentialsVolume, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: credentialsName(o.name),
		}}},
	)
	kando := kandoContainerFor(settings, spec.InitContainers)
	if o.cache {
		spec.Volumes = append(spec.Volumes, emptyDir(cacheVolume, cacheSize))
		kando.VolumeMounts = append(kando.VolumeMounts, corev1.VolumeMount{Name: cacheVolume, MountPath: cachePath})
		kando.Command = append(kando.Command, "--cache-dir="+cachePath)
	}
	if v := o.volume; v != nil {
		spec.Volumes = append(spec.Volumes, corev1.Volume{Name: filesVolume, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: v.claim},
		}})
		kando.VolumeMounts = append(kando.VolumeMounts, corev1.VolumeMount{Name: filesVolume, MountPath: filesPath, ReadOnly: v.readOnly})
		kando.SecurityContext.RunAsUser, kando.SecurityContext.RunAsGroup = &v.user, &v.group
	}
	if kandoOnly(p.Operation) {
		// Nothing uses the socket, and the pod ends with this container.
		kando.RestartPolicy, kando.StartupProbe = nil, nil
		spec.InitContainers, spec.Containers = nil, []corev1.Container{kando}
	} else {
		p.addCommand(settings, spec, kando, o.mountTools)
	}
	return finishPod(settings, spec, o)
}

// addCommand sets up the container with the user's command, and the ones that
// start before it.
func (p *parsedSpec) addCommand(settings *Settings, spec *corev1.PodSpec, kando corev1.Container, mountTools bool) {
	pipe := sharedPath + "/" + kandopipe.Name
	mounts := []corev1.VolumeMount{{Name: sharedVolume, MountPath: sharedPath}}
	spec.InitContainers = []corev1.Container{kando}
	if mountTools {
		pipe = toolsPath + "/" + kandopipe.Name
		mounts = append(mounts, corev1.VolumeMount{Name: toolsVolume, MountPath: toolsPath, ReadOnly: true})
		spec.Volumes = append(spec.Volumes, corev1.Volume{Name: toolsVolume, VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{
			Reference:  settings.Kando.Image,
			PullPolicy: settings.Kando.ImagePullPolicy,
		}}})
	} else {
		install := corev1.Container{
			Name:            installContainer,
			Image:           settings.Kando.Image,
			ImagePullPolicy: settings.Kando.ImagePullPolicy,
			Command:         []string{"/" + kandopipe.Name, "install", sharedPath},
			Resources:       *kando.Resources.DeepCopy(),
			SecurityContext: kando.SecurityContext.DeepCopy(),
			VolumeMounts:    mounts,
		}
		spec.InitContainers = []corev1.Container{install, kando}
	}

	c := &spec.Containers[0]
	c.VolumeMounts = append(c.VolumeMounts, mounts...)
	c.Env = append(c.Env, corev1.EnvVar{Name: datasocket.EnvSocket, Value: socketPath})
	c.Command, c.Args = escape(c.Command), escape(c.Args)
	switch p.Stream {
	case StreamStdout:
		c.Command = append([]string{pipe, "send", "--"}, c.Command...)
	case StreamStdin:
		c.Command = append([]string{pipe, "receive", "--"}, c.Command...)
	}
	secureContainer(c)
}

func finishPod(settings *Settings, spec *corev1.PodSpec, o podOptions) *corev1.Pod {
	no, yes := false, true
	timeout := int64(o.timeout.Seconds())
	grace := int64(terminationGracePeriod)
	group := int64(sharedGroup)
	spec.RestartPolicy = corev1.RestartPolicyNever
	spec.ActiveDeadlineSeconds = &timeout
	spec.TerminationGracePeriodSeconds = &grace
	spec.AutomountServiceAccountToken = &no
	spec.EnableServiceLinks = &no
	spec.SecurityContext = &corev1.PodSecurityContext{
		RunAsNonRoot:   &yes,
		FSGroup:        &group,
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	if v := o.volume; v != nil {
		// A new volume often belongs to root, and this lets the group write to it.
		// For a backup, Kubernetes could change the group of every file, so nothing
		// is set.
		spec.SecurityContext.FSGroup = &v.group
		if v.readOnly {
			spec.SecurityContext.FSGroup = nil
		}
	}
	spec.DNSPolicy = settings.Pod.DNSPolicy
	spec.DNSConfig = settings.Pod.DNSConfig
	spec.HostAliases = settings.Pod.HostAliases
	spec.SchedulerName = settings.Pod.SchedulerName
	spec.HostUsers = settings.Pod.HostUsers
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: o.name, Namespace: o.namespace, Labels: o.labels, Annotations: o.annotations},
		Spec:       *spec,
	}
}

// kandoContainerFor returns the container that holds the storage credentials. It
// is a sidecar: it starts before the user's command and outlives it.
func kandoContainerFor(settings *Settings, merged []corev1.Container) corev1.Container {
	always := corev1.ContainerRestartPolicyAlways
	yes, id := true, int64(kandoUser)
	kando := corev1.Container{
		Name:            kandoContainer,
		Image:           settings.Kando.Image,
		ImagePullPolicy: settings.Kando.ImagePullPolicy,
		RestartPolicy:   &always,
		Command: []string{
			"/kando", "job", "run",
			"--config-dir=" + configPath,
			"--credentials-dir=" + credentialsPath,
			"--state-dir=" + statePath,
		},
		Env: []corev1.EnvVar{{Name: datasocket.EnvSocket, Value: socketPath}},
		StartupProbe: &corev1.Probe{
			ProbeHandler:     corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"/kando", "job", "health"}}},
			PeriodSeconds:    1,
			TimeoutSeconds:   5,
			FailureThreshold: startupChecks,
		},
		SecurityContext: &corev1.SecurityContext{RunAsUser: &id, RunAsGroup: &id, ReadOnlyRootFilesystem: &yes},
		VolumeMounts: []corev1.VolumeMount{
			{Name: sharedVolume, MountPath: sharedPath},
			{Name: configVolume, MountPath: configPath, ReadOnly: true},
			{Name: credentialsVolume, MountPath: credentialsPath, ReadOnly: true},
			{Name: stateVolume, MountPath: statePath},
		},
	}
	for i := range merged {
		kando.Resources = merged[i].Resources
	}
	secureContainer(&kando)
	return kando
}

// secureContainer applies what the restricted Pod Security level asks for.
func secureContainer(c *corev1.Container) {
	if c.SecurityContext == nil {
		c.SecurityContext = &corev1.SecurityContext{}
	}
	no, yes := false, true
	c.SecurityContext.AllowPrivilegeEscalation = &no
	c.SecurityContext.RunAsNonRoot = &yes
	c.SecurityContext.Capabilities = &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}
	c.SecurityContext.SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
}

func emptyDir(name string, size resource.Quantity) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &size}}}
}

// escape keeps Kubernetes from replacing $(NAME) with the value of a variable.
func escape(args []string) []string {
	escaped := make([]string, len(args))
	for i, a := range args {
		escaped[i] = strings.ReplaceAll(a, "$", "$$")
	}
	return escaped
}

func configName(pod string) string      { return pod + "-job" }
func credentialsName(pod string) string { return pod + "-storage" }
func literalsName(pod string) string    { return pod + "-env" }

// isPerRun returns whether an input was made for a pod. In the namespace of an
// app, a pod also uses the app's own Secrets.
func isPerRun(pod, input string) bool { return strings.HasPrefix(input, pod+"-") }

// injected returns the containers of a pod that Kanister didn't ask for.
func injected(asked, created *corev1.Pod) []string {
	known := map[string]bool{}
	for _, containers := range [][]corev1.Container{asked.Spec.InitContainers, asked.Spec.Containers} {
		for i := range containers {
			known[containers[i].Name] = true
		}
	}
	var names []string
	for _, containers := range [][]corev1.Container{created.Spec.InitContainers, created.Spec.Containers} {
		for i := range containers {
			if !known[containers[i].Name] {
				names = append(names, containers[i].Name)
			}
		}
	}
	for i := range created.Spec.EphemeralContainers {
		names = append(names, created.Spec.EphemeralContainers[i].Name)
	}
	return names
}
