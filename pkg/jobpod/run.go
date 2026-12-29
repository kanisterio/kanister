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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kanisterio/errkit"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/field"
	"github.com/kanisterio/kanister/pkg/kandojob"
	"github.com/kanisterio/kanister/pkg/kube"
	"github.com/kanisterio/kanister/pkg/location"
	"github.com/kanisterio/kanister/pkg/log"
	"github.com/kanisterio/kanister/pkg/objectstore"
	"github.com/kanisterio/kanister/pkg/param"
)

// The labels and annotations of everything that belongs to a run. A Blueprint
// can't replace them.
const (
	// LabelJobPod marks job pods and their inputs.
	LabelJobPod = "kanister.io/job-pod"
	// LabelAppNamespace is the namespace of the app. An app admin can select it
	// in a NetworkPolicy to let only their own jobs reach their database.
	LabelAppNamespace = "kanister.io/app-namespace"
	// LabelActionSetUID is the UID of the ActionSet.
	LabelActionSetUID = "kanister.io/actionset-uid"
	// LabelControllerNamespace is the namespace of the controller, so that two
	// installations can share a backup namespace.
	LabelControllerNamespace = "kanister.io/controller-namespace"
	// LabelJobGroup is the same for all runs of one action for one app.
	LabelJobGroup = "kanister.io/job-group"
	// AnnotationActionSet has the namespace and name of the ActionSet.
	AnnotationActionSet = "kanister.io/actionset"

	podNamePrefix = "kanister-job-"

	// imageVolumeVersion is the first version of Kubernetes that runs programs
	// from an image volume.
	imageVolumeVersion = "1.36.0"

	defaultPollInterval = 2 * time.Second
	// logAttempts is how often the log of kando is requested.
	logAttempts = 3
	// apiSlack is how long the API may take on top of the timeouts of a pod.
	apiSlack = 2 * time.Minute
	// cleanupTimeout limits what is done after a run.
	cleanupTimeout = 5 * time.Minute
)

// Request is a run that a function asks for.
type Request struct {
	Spec
	Params param.TemplateParams
	// Path is the name of the backup, below the prefix of the Profile.
	Path string
	// Timeout limits how long the pod runs. Without it, the default of the
	// admin applies.
	Timeout time.Duration
	// PodLabels and PodAnnotations come from the Blueprint and the ActionSet.
	PodLabels      map[string]string
	PodAnnotations map[string]string
	// Dynamic is only needed for the snapshots of volumes.
	Dynamic dynamic.Interface
}

// mintSAS is a variable for tests.
var mintSAS = objectstore.MintAzureUserDelegationSAS

// active has the names of the pods whose runs haven't ended.
var active sync.Map

// run is the state of one run.
type run struct {
	Request
	// failedJob is the name of the pod whose snapshot is deleted. It is empty for
	// a snapshot that the Blueprint names.
	failedJob  string
	cli        kubernetes.Interface
	settings   *Settings
	controller string
	poll       time.Duration
	// kandoLog returns the log of the kando container.
	kandoLog func(ctx context.Context, previous bool) ([]byte, error)
	// lastLog is what kandoLog returned last.
	lastLog []byte
	// deletionLog replaces kandoLog for the pod of removeSnapshot in tests.
	deletionLog func(ctx context.Context, previous bool) ([]byte, error)

	// These are only set for Kopia.
	kopia              *kandojob.Kopia
	passwordSecret     *SecretKey
	repositoryPassword string

	// These are only set for the operations with a volume. volumesExist says that
	// there can be temporary snapshots or volumes.
	volume             *FileVolume
	volumesExist       bool
	snapshotErrorLimit time.Duration

	pod         *corev1.Pod
	inputs      *inputs
	credentials *kandojob.Credentials
	config      []byte
	status      crv1alpha1.PhaseRun
	// report says that the run is recorded in the ActionSet.
	report bool

	// secrets has the names of the Secrets that were created.
	secrets []string
	// before is the version of the object at Path before the run.
	before    string
	beforeErr error
	// podExists says that the pod has to be deleted at some time, and ended that
	// all its containers have stopped.
	podExists, ended bool
	// mayHaveData says that the command had a chance to send data.
	mayHaveData bool
}

// Run starts a job pod, waits for it and cleans up. The error is always a
// *RunError.
func Run(ctx context.Context, cli kubernetes.Interface, req Request) (*kandojob.Result, error) {
	return newRun(cli, req).do(ctx)
}

func newRun(cli kubernetes.Interface, req Request) *run {
	r := &run{Request: req, cli: cli, poll: defaultPollInterval, snapshotErrorLimit: snapshotErrorLimit}
	r.kandoLog = func(ctx context.Context, previous bool) ([]byte, error) {
		options := &corev1.PodLogOptions{Container: kandoContainer, Previous: previous}
		return cli.CoreV1().Pods(r.pod.Namespace).GetLogs(r.pod.Name, options).DoRaw(ctx)
	}
	return r
}

func (r *run) do(ctx context.Context) (*kandojob.Result, error) {
	name := podNamePrefix + rand.String(10)
	ctx = field.Context(ctx, "JobPod", name)
	start := metav1.Now()
	r.status = crv1alpha1.PhaseRun{Operation: string(r.Operation), PodName: name, Path: r.Path, StartTime: &start}
	active.Store(name, true)
	defer active.Delete(name)

	r.report = true
	result, failure := r.attempt(ctx, name)
	// Everything has to be cleaned up even if the ActionSet was deleted.
	ctx = context.WithoutCancel(ctx)
	r.cleanup(ctx, result, failure)
	volumesLeft := !r.cleanupVolumes(ctx)
	end := metav1.Now()
	r.status.EndTime = &end
	if failure != nil && r.volume != nil {
		r.keepKandoLog(ctx, failure)
	}
	if failure != nil {
		r.status.Reason, r.status.ExitCode = string(failure.Reason), failure.ExitCode
		if r.status.LeftBehind {
			failure.Message += fmt.Sprintf(". Data may be left at %s and has to be removed", r.status.Path)
		}
		if volumesLeft {
			failure.Message += fmt.Sprintf(". Snapshots or volumes with the label %s=%s may be left and have to be removed", LabelJob, name)
		}
		log.Error().WithContext(ctx).WithError(failure.cause).Print("A job failed", field.M{"Reason": string(failure.Reason)})
	}
	r.status.LeftBehind = r.status.LeftBehind || volumesLeft
	if err := Report(ctx, r.status); err != nil {
		log.Error().WithContext(ctx).WithError(err).Print("The end of a job couldn't be recorded in the ActionSet")
	}
	if failure != nil {
		return nil, failure
	}
	return result, nil
}

// attempt does everything except the cleanup.
func (r *run) attempt(ctx context.Context, name string) (*kandojob.Result, *RunError) {
	if failure := r.prepare(ctx, name); failure != nil {
		return nil, failure
	}
	if r.report {
		if err := Report(ctx, r.status); err != nil {
			return nil, fail(ReasonInternalError, err, "the run couldn't be recorded in the ActionSet")
		}
	}
	if r.volume != nil {
		if failure := r.provideVolume(ctx); failure != nil {
			return nil, failure
		}
	}
	result, failure := r.execute(ctx)
	if failure == nil && r.volume != nil {
		// The files are complete, so this isn't interrupted.
		failure = r.finishVolume(context.WithoutCancel(ctx))
	}
	return result, failure
}

// prepare does everything that can fail before a pod exists.
func (r *run) prepare(ctx context.Context, name string) *RunError {
	var err error
	if r.settings, err = LoadSettings(); err != nil {
		return fail(ReasonInternalError, err, "the settings for job pods aren't valid")
	}
	if r.controller, err = kube.GetControllerNamespace(); err != nil {
		return fail(ReasonInternalError, err, "the namespace of Kanister isn't known")
	}
	app := r.Params.Target.Namespace
	namespace, err := jobNamespace(r.settings, r.Params.JobNamespace, app, r.controller)
	if err != nil {
		return fail(ReasonPodRejected, err, "%s", err.Error())
	}
	r.status.Namespace = namespace
	if err := checkSameNamespace(r.Params, app); err != nil {
		return fail(ReasonPodRejected, err, "%s", err.Error())
	}
	if r.Params.Profile == nil {
		return fail(ReasonPodRejected, nil, "the action needs a profile")
	}
	if err := r.prepareVolume(); err != nil {
		return fail(ReasonPodRejected, err, "%s", err.Error())
	}
	if err := r.prepareLocation(name); err != nil {
		return err
	}
	if err := r.build(name, app); err != nil {
		return fail(ReasonPodRejected, err, "%s", oneLine(err))
	}
	if err := r.inputs.read(ctx, r.cli); err != nil {
		return fail(ReasonInputNotReadable, err, "%s", err.Error())
	}
	if r.passwordSecret != nil {
		if r.repositoryPassword, err = r.password(ctx); err != nil {
			return fail(ReasonInputNotReadable, err, "%s", err.Error())
		}
	}
	if r.credentials, err = r.jobCredentials(ctx); err != nil {
		return fail(r.storageReason(), err, "Kanister couldn't get credentials for the storage")
	}
	if r.Operation == kandojob.OperationBackup && r.kopia == nil {
		r.before, r.beforeErr = location.ObjectVersion(ctx, *r.Params.Profile, r.credentials.Storage, r.Path)
	}
	return nil
}

// prepareLocation finds out where the backup is.
func (r *run) prepareLocation(name string) *RunError {
	server := r.Params.Profile.Location.Type == crv1alpha1.LocationTypeKopia
	if _, err := location.ProviderConfig(r.Params.Profile.Location, r.Params.Profile.SkipSSLVerify); err != nil && !server {
		return fail(ReasonPodRejected, err, "backups can't be stored in a location of the type %s", r.Params.Profile.Location.Type)
	}
	if server && r.Kopia == nil {
		return fail(ReasonPodRejected, nil, "the profile of a Kopia server needs format: kopia")
	}
	if r.Kopia != nil {
		if err := r.prepareKopia(name); err != nil {
			return fail(ReasonPodRejected, err, "%s", oneLine(err))
		}
	}
	// The snapshots of a server have no path.
	if err := checkPath(r.Path); err != nil && (!server || r.Operation == kandojob.OperationBackup || r.Path != "") {
		return fail(ReasonPodRejected, err, "%s", err.Error())
	}
	r.status.Path = r.Path
	if server && r.Path == "" && r.volume != nil {
		r.status.Path = r.volumeSource()
	}
	return nil
}

func (r *run) storageReason() Reason {
	switch {
	case r.Operation.IsRestore():
		return ReasonDownloadFailed
	case r.Operation == kandojob.OperationDelete:
		return ReasonDeleteFailed
	default:
		return ReasonUploadFailed
	}
}

// build makes the pod and finds its inputs.
func (r *run) build(name, app string) error {
	parsed, err := r.Spec.parse()
	if err != nil {
		return err
	}
	spec, err := parsed.merge(r.settings, r.Params.PodOverride)
	if err != nil {
		return err
	}
	if err := checkLimits(r.settings, spec); err != nil {
		return err
	}
	if r.Timeout == 0 {
		r.Timeout = r.settings.DefaultTimeout.Duration
	}
	if r.Timeout < time.Second {
		return errkit.New("timeout must be at least a second")
	}
	namespace := r.status.Namespace
	r.inputs = takeInputs(spec, name, app, namespace != app)
	var volume *podVolume
	var files *kandojob.Volume
	if r.volume != nil {
		volume = &podVolume{
			claim:    r.jobClaim(name, namespace),
			readOnly: r.Operation == kandojob.OperationBackupVolume,
			user:     int64(*r.volume.RunAs.User),
			group:    int64(*r.volume.RunAs.Group),
		}
		files = &kandojob.Volume{Folder: filesPath, Source: r.volumeSource()}
	}
	r.pod = parsed.complete(r.settings, spec, podOptions{
		volume:      volume,
		name:        name,
		namespace:   namespace,
		labels:      r.labels(app),
		annotations: r.annotations(),
		timeout:     r.Timeout,
		cache:       r.kopia != nil,
		mountTools:  r.settings.PipeDelivery == PipeDeliveryAuto && supportsImageVolumes(r.cli),
	})
	r.config, err = json.Marshal(kandojob.Config{
		Operation:     r.Operation,
		Location:      r.Params.Profile.Location,
		SkipSSLVerify: r.Params.Profile.SkipSSLVerify,
		Path:          r.Path,
		Kopia:         r.kopia,
		Volume:        files,
	})
	return err
}

func (r *run) labels(app string) map[string]string {
	labels := map[string]string{}
	maps.Copy(labels, r.PodLabels)
	labels[LabelJobPod] = strconv.FormatBool(true)
	labels[LabelAppNamespace] = app
	labels[LabelControllerNamespace] = r.controller
	target := r.Params.Target
	group := []string{app, target.Kind, target.Group, target.Resource, target.Name}
	if as := r.Params.ActionSet; as != nil {
		labels[LabelActionSetUID] = as.UID
		group = append(group, as.Action)
	}
	sum := sha256.Sum256([]byte(strings.Join(group, "\n")))
	labels[LabelJobGroup] = hex.EncodeToString(sum[:16])
	return labels
}

func (r *run) annotations() map[string]string {
	annotations := map[string]string{}
	maps.Copy(annotations, r.PodAnnotations)
	if as := r.Params.ActionSet; as != nil {
		annotations[AnnotationActionSet] = as.Namespace + "/" + as.Name
	}
	return annotations
}

// supportsImageVolumes returns whether programs in an image volume can be run.
func supportsImageVolumes(cli kubernetes.Interface) bool {
	info, err := cli.Discovery().ServerVersion()
	if err != nil {
		return false
	}
	v, err := version.ParseGeneric(info.GitVersion)
	return err == nil && v.AtLeast(version.MustParseGeneric(imageVolumeVersion))
}

// execute creates the pod with its inputs, and waits for it.
func (r *run) execute(ctx context.Context) (*kandojob.Result, *RunError) {
	created, err := r.cli.CoreV1().Pods(r.pod.Namespace).Create(ctx, r.pod, metav1.CreateOptions{})
	if err != nil {
		return nil, r.createError(err)
	}
	r.podExists = true
	if names := injected(r.pod, created); len(names) > 0 {
		return nil, fail(ReasonPodRejected, nil,
			"another webhook added the containers %s to the pod. An annotation in podAnnotations can usually prevent that", strings.Join(names, ", "))
	}
	if err := r.createInputs(ctx, created); err != nil {
		return nil, fail(ReasonInternalError, err, "the inputs of the pod couldn't be created in the namespace %s", r.pod.Namespace)
	}
	renewCtx, stop := context.WithCancel(ctx)
	var renewal sync.WaitGroup
	renewal.Go(func() { r.renewCredentials(renewCtx, created) })
	o := r.wait(ctx)
	stop()
	renewal.Wait()

	r.mayHaveData = o.pod == nil || o.lost || commandStarted(o.pod)
	var result *kandojob.Result
	if o.pod != nil {
		result, o.logErr = r.kandoResult(context.WithoutCancel(ctx), o.pod)
	}
	return result, evaluate(r.Operation, o, result)
}

// createError explains why Kubernetes didn't create the pod.
func (r *run) createError(err error) *RunError {
	namespace := r.pod.Namespace
	switch {
	case apierrors.IsNotFound(err):
		return fail(ReasonPodRejected, err, "the namespace %s doesn't exist", namespace)
	case apierrors.IsForbidden(err), apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		// The message can only repeat what the Blueprint says.
		return fail(ReasonPodRejected, err, "Kubernetes refused the pod: %s", oneLine(err))
	default:
		return fail(ReasonInternalError, err, "the pod couldn't be created in the namespace %s", namespace)
	}
}

func (r *run) createInputs(ctx context.Context, pod *corev1.Pod) error {
	secrets, configMaps := r.inputs.objects(func(name string) metav1.ObjectMeta { return r.inputMeta(pod, name) })
	configMaps = append(configMaps, &corev1.ConfigMap{
		ObjectMeta: r.inputMeta(pod, configName(pod.Name)),
		Data:       map[string]string{kandojob.ConfigFile: string(r.config)},
	})
	credentials, err := r.credentialsSecret(pod, r.credentials)
	if err != nil {
		return err
	}
	secrets = append(secrets, credentials)
	for _, m := range configMaps {
		if _, err := r.cli.CoreV1().ConfigMaps(pod.Namespace).Create(ctx, m, metav1.CreateOptions{}); err != nil {
			return errkit.Wrap(err, "Failed to create a ConfigMap")
		}
	}
	for _, s := range secrets {
		// A request can fail after it was carried out, so the name is noted first.
		r.secrets = append(r.secrets, s.Name)
		if _, err := r.cli.CoreV1().Secrets(pod.Namespace).Create(ctx, s, metav1.CreateOptions{}); err != nil {
			return errkit.Wrap(err, "Failed to create a Secret")
		}
	}
	return nil
}

// inputLabels are the labels of the pod that its inputs have, too.
var inputLabels = []string{LabelJobPod, LabelAppNamespace, LabelControllerNamespace, LabelActionSetUID}

// inputMeta makes the pod the owner, so that Kubernetes deletes an input with the
// pod even if the controller can't.
func (r *run) inputMeta(pod *corev1.Pod, name string) metav1.ObjectMeta {
	labels := map[string]string{}
	for _, key := range inputLabels {
		if v, ok := r.pod.Labels[key]; ok {
			labels[key] = v
		}
	}
	return metav1.ObjectMeta{
		Name:      name,
		Namespace: pod.Namespace,
		Labels:    labels,
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "v1",
			Kind:       "Pod",
			Name:       pod.Name,
			UID:        pod.UID,
		}},
	}
}

// outcome is what became of a pod.
type outcome struct {
	// pod is the last known state, or nil if there never was one.
	pod *corev1.Pod
	// Why the wait ended, if the pod didn't finish.
	lost, late, stuck, crashing, canceled bool
	// noVolume says that the pod is stuck because its volume doesn't exist.
	noVolume bool
	// logErr says why the log of kando couldn't be read.
	logErr error
}

// wait returns when a pod has finished, or won't.
func (r *run) wait(ctx context.Context) outcome {
	startLimit := time.Now().Add(kube.GetPodReadyWaitTimeout())
	volumeLimit := time.Now().Add(r.Timeout)
	runLimit := r.Timeout + terminationGracePeriod*time.Second + apiSlack
	limit := startLimit.Add(runLimit)
	var o outcome
	for {
		pod, err := r.cli.CoreV1().Pods(r.pod.Namespace).Get(ctx, r.pod.Name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			r.podExists = false
			o.lost = true
			return o
		case err != nil && ctx.Err() == nil:
			// The pod goes on without the API server.
			log.Error().WithContext(ctx).WithError(err).Print("The state of a job pod couldn't be read")
		case err == nil:
			o.pod = pod
			if finished(pod) {
				r.ended = true
				return o
			}
			o.lost = deletedLongAgo(pod)
			o.crashing = kandoKeepsCrashing(pod)
			o.stuck = !commandStarted(pod) && time.Now().After(startLimit)
			if o.stuck && r.volume != nil {
				state := r.volumeState(ctx)
				o.noVolume = state == volumeWaiting || state == volumeCreating
				if state == volumeCreating && time.Now().Before(volumeLimit) {
					o.stuck = false
					startLimit = time.Now().Add(kube.GetPodReadyWaitTimeout())
					limit = startLimit.Add(runLimit)
				}
			}
		}
		o.late = time.Now().After(limit)
		if o.lost || o.crashing || o.stuck || o.late {
			return o
		}
		select {
		case <-ctx.Done():
			o.canceled = true
			return o
		case <-time.After(r.poll):
		}
	}
}

// kandoResult reads the result of the kando container. If the container was
// restarted, the result is in the log from before.
func (r *run) kandoResult(ctx context.Context, pod *corev1.Pod) (*kandojob.Result, error) {
	status := kandoStatus(pod)
	if status == nil || status.State.Waiting != nil && status.RestartCount == 0 {
		return nil, nil
	}
	logs := []bool{false}
	if status.RestartCount > 0 {
		logs = append(logs, true)
	}
	var err error
	for _, previous := range logs {
		var result *kandojob.Result
		if result, err = r.findResult(ctx, previous); result != nil {
			return result, nil
		}
	}
	return nil, err
}

// findResult tries more than once, because a log comes from the node, and a good
// backup counts as failed without it.
func (r *run) findResult(ctx context.Context, previous bool) (result *kandojob.Result, err error) {
	for range logAttempts {
		var data []byte
		if data, err = r.kandoLog(ctx, previous); err == nil {
			r.lastLog = data
			return kandojob.FindResult(bytes.NewReader(data))
		}
		time.Sleep(r.poll)
	}
	return nil, err
}

// jobCredentials returns what kando needs to use the storage of a Profile.
func (r *run) jobCredentials(ctx context.Context) (*kandojob.Credentials, error) {
	profile := r.Params.Profile
	c := &kandojob.Credentials{}
	r.addKopiaCredentials(c)
	if profile.Location.Type == crv1alpha1.LocationTypeKopia {
		return c, nil
	}
	permissions := objectstore.AllAzureSASPermissions()
	if r.Operation.IsRestore() {
		permissions = objectstore.AzureSASPermissions{Read: true, List: true}
	}
	secret, expires, err := location.Secret(ctx, *profile)
	if err != nil {
		return nil, err
	}
	if a := secret.Azure; a != nil && a.FederatedIdentity {
		// The identity belongs to the controller. The pod gets a token that
		// only works for this container.
		if a.SASToken, err = mintSAS(ctx, a.StorageAccount, profile.Location.Bucket, permissions); err != nil {
			return nil, err
		}
		expires = time.Now().Add(objectstore.AzureSASValidity)
	}
	c.Storage = secret
	if !expires.IsZero() {
		c.Expires = &expires
	}
	return c, nil
}

// oneLine returns the message of an error without line breaks.
func oneLine(err error) string {
	return strings.Join(strings.FieldsFunc(err.Error(), func(c rune) bool { return c == '\n' }), "; ")
}
