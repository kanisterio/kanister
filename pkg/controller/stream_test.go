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

package controller

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/check.v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	crclientv1alpha1 "github.com/kanisterio/kanister/pkg/client/clientset/versioned/typed/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/jobpod"
	"github.com/kanisterio/kanister/pkg/kube"
	"github.com/kanisterio/kanister/pkg/location"
	"github.com/kanisterio/kanister/pkg/param"
	"github.com/kanisterio/kanister/pkg/resource"
	"github.com/kanisterio/kanister/pkg/testutil"

	_ "github.com/kanisterio/kanister/pkg/function"
)

const (
	// testKandoImageEnv names a kando image of the code under test that the
	// nodes already have.
	testKandoImageEnv = "TEST_KANDO_IMAGE"
	// testToolsImage stands for the image of a user. It knows nothing of Kanister.
	testToolsImage = "docker.io/library/busybox:1.37"

	runTimeout = 3 * time.Minute
)

// StreamSuite runs StreamBackup and StreamRestore in a cluster. The controller runs
// in the test itself.
type StreamSuite struct {
	cli        kubernetes.Interface
	crCli      crclientv1alpha1.CrV1alpha1Interface
	controller string
	app        string
	backups    string
	kando      string
	stop       func()
	// canClean says whether the test reaches the storage under the same name as
	// the pods. Otherwise the controller can't delete partial backups.
	canClean bool
}

var _ = check.Suite(&StreamSuite{})

func (s *StreamSuite) SetUpSuite(c *check.C) {
	s.kando = os.Getenv(testKandoImageEnv)
	if s.kando == "" {
		c.Skip(testKandoImageEnv + " isn't set")
	}
	ctx := context.Background()
	config, err := kube.LoadConfig()
	c.Assert(err, check.IsNil)
	s.cli, err = kubernetes.NewForConfig(config)
	c.Assert(err, check.IsNil)
	s.crCli, err = crclientv1alpha1.NewForConfig(config)
	c.Assert(err, check.IsNil)
	c.Assert(resource.CreateCustomResources(ctx, config), check.IsNil)

	s.controller = s.namespace(c, "controller", nil)
	s.app = s.namespace(c, "orders", nil)
	s.backups = s.namespace(c, "backups", map[string]string{"pod-security.kubernetes.io/enforce": "restricted"})

	meta := metav1.ObjectMeta{Name: "orders-db"}
	_, err = s.cli.CoreV1().Secrets(s.app).Create(ctx, &corev1.Secret{ObjectMeta: meta, StringData: map[string]string{"password": "p$(A) w", "admin": "no"}}, metav1.CreateOptions{})
	c.Assert(err, check.IsNil)
	_, err = s.cli.CoreV1().ConfigMaps(s.app).Create(ctx, &corev1.ConfigMap{ObjectMeta: meta, Data: map[string]string{"host": "db"}}, metav1.CreateOptions{})
	c.Assert(err, check.IsNil)
	secret, err := s.cli.CoreV1().Secrets(s.controller).Create(ctx, testutil.NewTestProfileSecret(), metav1.CreateOptions{})
	c.Assert(err, check.IsNil)
	_, err = s.cli.CoreV1().Secrets(s.controller).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "orders-kopia"}, StringData: map[string]string{"password": "secret-output-1", "wrong": "secret-output-2"},
	}, metav1.CreateOptions{})
	c.Assert(err, check.IsNil)
	profile := testutil.NewTestProfile(s.controller, secret.GetName())
	profile.Name = "storage"
	profile.Location.Bucket = testutil.TestS3BucketName
	profile.Location.Prefix = s.controller
	profile.Location.Endpoint = os.Getenv("LOCATION_CLUSTER_ENDPOINT")
	_, err = s.crCli.Profiles(s.controller).Create(ctx, profile, metav1.CreateOptions{})
	c.Assert(err, check.IsNil)
	broken := profile.DeepCopy()
	broken.Name = "broken"
	broken.Location.Bucket = "bucket-that-does-not-exist"
	_, err = s.crCli.Profiles(s.controller).Create(ctx, broken, metav1.CreateOptions{})
	c.Assert(err, check.IsNil)
	if u, err := url.Parse(profile.Location.Endpoint); err == nil && u.Host != "" {
		conn, err := net.DialTimeout("tcp", u.Host, 5*time.Second)
		if s.canClean = err == nil; s.canClean {
			_ = conn.Close()
		}
	}

	c.Assert(os.Setenv(kube.PodNSEnvVar, s.controller), check.IsNil)
	s.settings(c, "")
	s.stop = s.start(c)
}

func (s *StreamSuite) TearDownSuite(c *check.C) {
	if s.stop != nil {
		s.stop()
	}
	for _, ns := range []string{s.controller, s.app, s.backups} {
		if ns != "" {
			_ = s.cli.CoreV1().Namespaces().Delete(context.Background(), ns, metav1.DeleteOptions{})
		}
	}
	_ = os.Unsetenv(kube.PodNSEnvVar)
	_ = os.Unsetenv(jobpod.SettingsFileEnv)
}

func (s *StreamSuite) SetUpTest(c *check.C) { s.settings(c, "") }

func (s *StreamSuite) start(c *check.C) (stop func()) {
	config, err := kube.LoadConfig()
	c.Assert(err, check.IsNil)
	ctx, cancel := context.WithCancel(context.Background())
	c.Assert(New(config, nil).StartWatch(ctx, s.controller), check.IsNil)
	return cancel
}

func (s *StreamSuite) namespace(c *check.C, name string, labels map[string]string) string {
	ns, err := s.cli.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "kanister-stream-" + name + "-", Labels: labels},
	}, metav1.CreateOptions{})
	c.Assert(err, check.IsNil)
	return ns.Name
}

func (s *StreamSuite) settings(c *check.C, more string) {
	path := filepath.Join(c.MkDir(), "settings.yaml")
	text := fmt.Sprintf("namespace: %s\n%s", s.backups, more)
	if !strings.Contains(more, "kando:") {
		text += fmt.Sprintf("\nkando: {image: %q, imagePullPolicy: IfNotPresent}", s.kando)
	}
	c.Assert(os.WriteFile(path, []byte(text), 0o600), check.IsNil)
	c.Assert(os.Setenv(jobpod.SettingsFileEnv, path), check.IsNil)
}

// launch starts one phase. The change can be nil.
func (s *StreamSuite) launch(c *check.C, function, arguments string, change func(*crv1alpha1.ActionSpec)) string {
	ctx := context.Background()
	args := map[string]any{}
	c.Assert(yaml.Unmarshal([]byte(arguments), &args), check.IsNil)
	run := &crv1alpha1.BlueprintAction{Phases: []crv1alpha1.BlueprintPhase{{Func: function, Name: "stream", Args: args}}}
	if function != "StreamDelete" {
		run.OutputArtifacts = map[string]crv1alpha1.Artifact{"out": {KeyValue: map[string]string{"size": "{{ .Phases.stream.Output.size }}"}}}
	}
	bp, err := s.crCli.Blueprints(s.controller).Create(ctx, &crv1alpha1.Blueprint{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "stream-"},
		Actions:    map[string]*crv1alpha1.BlueprintAction{"run": run},
	}, metav1.CreateOptions{})
	c.Assert(err, check.IsNil)
	action := crv1alpha1.ActionSpec{
		Name:      "run",
		Blueprint: bp.Name,
		Object:    crv1alpha1.ObjectReference{APIVersion: "v1", Resource: "configmaps", Name: "orders-db", Namespace: s.app},
		Profile:   &crv1alpha1.ObjectReference{Name: "storage", Namespace: s.controller},
		Options:   map[string]string{"greeting": `it's "$HOME" $(HOST); exit 9`},
	}
	if change != nil {
		change(&action)
	}
	as, err := s.crCli.ActionSets(s.controller).Create(ctx, &crv1alpha1.ActionSet{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "stream-"},
		Spec:       &crv1alpha1.ActionSetSpec{Actions: []crv1alpha1.ActionSpec{action}},
	}, metav1.CreateOptions{})
	c.Assert(err, check.IsNil)
	return as.Name
}

// waitFor returns the ActionSet once a condition is met.
func (s *StreamSuite) waitFor(c *check.C, name string, done func(*crv1alpha1.ActionSet) bool) *crv1alpha1.ActionSet {
	for limit := time.Now().Add(runTimeout); time.Now().Before(limit); time.Sleep(200 * time.Millisecond) {
		as, err := s.crCli.ActionSets(s.controller).Get(context.Background(), name, metav1.GetOptions{})
		c.Assert(err, check.IsNil)
		if as.Status != nil && len(as.Status.Actions) > 0 && done(as) {
			return as
		}
	}
	c.Fatalf("The ActionSet %s took too long", name)
	return nil
}

func (s *StreamSuite) finish(c *check.C, name string) *crv1alpha1.ActionSet {
	return s.waitFor(c, name, func(as *crv1alpha1.ActionSet) bool {
		return as.Status.State == crv1alpha1.StateComplete || as.Status.State == crv1alpha1.StateFailed
	})
}

func (s *StreamSuite) succeeds(c *check.C, function, arguments string, change func(*crv1alpha1.ActionSpec)) crv1alpha1.Phase {
	as := s.finish(c, s.launch(c, function, arguments, change))
	c.Assert(as.Status.State, check.Equals, crv1alpha1.StateComplete, check.Commentf("%+v", as.Status))
	phase := as.Status.Actions[0].Phases[0]
	c.Assert(phase.Run.Reason, check.Equals, "")
	s.checkClean(c, *phase.Run, 0)
	return phase
}

func (s *StreamSuite) fails(c *check.C, reason jobpod.Reason, message, function, arguments string, change func(*crv1alpha1.ActionSpec)) *crv1alpha1.PhaseRun {
	return s.failed(c, s.launch(c, function, arguments, change), reason, message)
}

func (s *StreamSuite) failed(c *check.C, name string, reason jobpod.Reason, message string) *crv1alpha1.PhaseRun {
	as := s.finish(c, name)
	comment := check.Commentf("%+v", as.Status)
	c.Assert(as.Status.State, check.Equals, crv1alpha1.StateFailed, comment)
	run := as.Status.Actions[0].Phases[0].Run
	c.Assert(run, check.NotNil, comment)
	c.Assert(run.Reason, check.Equals, string(reason), comment)
	if !s.canClean {
		message += `(\. Data may be left at .* and has to be removed)?`
	}
	c.Assert(as.Status.Error.Message, check.Matches, string(reason)+": "+message)
	c.Assert(strings.Contains(as.Status.Error.Message, "secret-output"), check.Equals, false)
	s.checkClean(c, *run, 1)
	return run
}

// checkClean makes sure that no Secret of a run is left, and at most some pods.
func (s *StreamSuite) checkClean(c *check.C, run crv1alpha1.PhaseRun, pods int) {
	if run.Namespace != s.backups {
		return
	}
	secrets, err := s.cli.CoreV1().Secrets(run.Namespace).List(context.Background(), metav1.ListOptions{})
	c.Assert(err, check.IsNil)
	for _, secret := range secrets.Items {
		c.Assert(strings.HasPrefix(secret.Name, run.PodName), check.Equals, false)
	}
	list, err := s.cli.CoreV1().Pods(run.Namespace).List(context.Background(), metav1.ListOptions{FieldSelector: "metadata.name=" + run.PodName})
	c.Assert(err, check.IsNil)
	left := 0
	for _, p := range list.Items {
		if p.DeletionTimestamp == nil {
			left++
		}
	}
	c.Assert(left <= pods, check.Equals, true)
}

// stored returns whether there is a backup. It needs canClean.
func (s *StreamSuite) stored(c *check.C, path string) bool {
	profile, err := s.crCli.Profiles(s.controller).Get(context.Background(), "storage", metav1.GetOptions{})
	c.Assert(err, check.IsNil)
	p := param.Profile{Location: profile.Location, Credential: param.Credential{Type: param.CredentialTypeKeyPair, KeyPair: &param.KeyPair{ID: "a", Secret: "b"}}}
	secret, _, err := location.Secret(context.Background(), p)
	c.Assert(err, check.IsNil)
	version, err := location.ObjectVersion(context.Background(), p, secret, path)
	c.Assert(err, check.IsNil)
	return version != ""
}

// command returns the arguments for a shell script in the image of the user.
func command(path, script string, more ...string) string {
	return fmt.Sprintf(`
path: %s
container:
  image: %s
  command: [sh, -c, %q]
  securityContext: {runAsUser: 1234}
  env:
  - {name: PASSWORD, valueFrom: {secretKeyRef: {name: orders-db, key: password}}}
  - {name: HOST, valueFrom: {configMapKeyRef: {name: orders-db, key: host}}}
  - {name: GREETING, value: "{{ .Options.greeting }}"}
%s`, path, testToolsImage, script, strings.Join(more, "\n"))
}

const (
	printsInputs  = `echo secret-output >&2; printf '%s|%s|%s|' "$PASSWORD" "$HOST" "$GREETING"; head -c 20000000 /dev/zero`
	checksInputs  = `cat > /tmp/got; printf '%s|%s|%s|' "$PASSWORD" "$HOST" "$GREETING" > /tmp/want; head -c 20000000 /dev/zero >> /tmp/want; cmp /tmp/want /tmp/got`
	inputsAndData = 20000000 + int64(len(`p$(A) w|db|it's "$HOME" $(HOST); exit 9|`))
)

func (s *StreamSuite) TestBackupAndRestore(c *check.C) {
	for _, tc := range []struct{ name, settings, jobNamespace string }{
		{"init", "", ""},
		{"image", "pipeDelivery: auto", ""},
		{"app", "", s.app},
	} {
		s.settings(c, tc.settings)
		change := func(a *crv1alpha1.ActionSpec) { a.JobNamespace = tc.jobNamespace }
		path := "roundtrip/" + tc.name
		phase := s.succeeds(c, "StreamBackup", command(path, printsInputs), change)
		c.Assert(phase.Output["path"], check.Equals, path)
		c.Assert(fmt.Sprint(phase.Output["size"]), check.Equals, fmt.Sprint(inputsAndData))
		c.Assert(phase.Run.Path, check.Equals, path)
		want := s.backups
		if tc.jobNamespace != "" {
			want = s.app
		}
		c.Assert(phase.Run.Namespace, check.Equals, want)
		phase = s.succeeds(c, "StreamRestore", command(path, checksInputs), change)
		c.Assert(fmt.Sprint(phase.Output["size"]), check.Equals, fmt.Sprint(inputsAndData))
	}
}

func (s *StreamSuite) TestSocketMode(c *check.C) {
	send := `/kanister/kando-pipe send -- echo hello`
	s.succeeds(c, "StreamBackup", command("socket/good", send, "stream: socket"), nil)
	s.succeeds(c, "StreamRestore", command("socket/good", `/kanister/kando-pipe receive -- grep hello`, "stream: socket"), nil)

	// The data was saved before the script failed, so it has to be deleted.
	message := "the backup command exited with code 4"
	if !s.canClean {
		message += ". Data may be left at socket/bad and has to be removed"
	}
	run := s.fails(c, jobpod.ReasonCommandFailed, message, "StreamBackup", command("socket/bad", send+"; exit 4", "stream: socket"), nil)
	c.Assert(*run.ExitCode, check.Equals, int32(4))
	c.Assert(run.LeftBehind, check.Equals, !s.canClean)
	if s.canClean {
		c.Assert(s.stored(c, "socket/good"), check.Equals, true)
		c.Assert(s.stored(c, "socket/bad"), check.Equals, false)
	}
}

// kopiaArgs are the arguments for a repository. The key is the one of the password.
func kopiaArgs(repository, key, snapshot string) string {
	args := fmt.Sprintf("format: kopia\nkopia:\n  repositoryPath: %s\n  passwordSecret: {name: orders-kopia, key: %s}\n", repository, key)
	if snapshot != "" {
		args += fmt.Sprintf("  snapshot: '%s'\n", snapshot)
	}
	return args
}

func kopiaCommand(repository, key, snapshot, script string, more ...string) string {
	_, rest, _ := strings.Cut(command("", script, more...), "container:")
	return kopiaArgs(repository, key, snapshot) + "container:" + rest
}

func (s *StreamSuite) TestKopia(c *check.C) {
	const repository = "kopia/orders"
	backup := func() string {
		phase := s.succeeds(c, "StreamBackup", kopiaCommand(repository, "password", "", printsInputs), nil)
		c.Assert(phase.Output["repositoryPath"], check.Equals, repository)
		c.Assert(fmt.Sprint(phase.Output["size"]), check.Equals, fmt.Sprint(inputsAndData))
		return fmt.Sprint(phase.Output["kopiaSnapshot"])
	}
	restore := func(snapshot string) string {
		return kopiaCommand(repository, "password", snapshot, checksInputs)
	}
	first, second := backup(), backup()
	c.Assert(first == second, check.Equals, false)
	s.succeeds(c, "StreamRestore", restore(first), nil)
	s.succeeds(c, "StreamDelete", kopiaArgs(repository, "password", first), nil)
	s.succeeds(c, "StreamDelete", kopiaArgs(repository, "password", first), nil)
	s.fails(c, jobpod.ReasonDownloadFailed, ".*", "StreamRestore", restore(first), nil)
	s.succeeds(c, "StreamRestore", restore(second), nil)
}

func (s *StreamSuite) TestKopiaFailures(c *check.C) {
	// The snapshot was saved before the script failed, and another pod deletes it.
	// That works without access from the controller to the storage.
	send := `/kanister/kando-pipe send -- echo hello`
	run := s.fails(c, jobpod.ReasonCommandFailed, "the backup command exited with code 4", "StreamBackup",
		kopiaCommand("kopia/failures", "password", "", send+"; exit 4", "stream: socket"), nil)
	c.Assert(run.LeftBehind, check.Equals, false)
	s.fails(c, jobpod.ReasonRepositoryUnavailable, ".*", "StreamBackup", kopiaCommand("kopia/failures", "wrong", "", "echo a"), nil)
	snapshot := `{"id":"none","logicalSize":1,"physicalSize":1}`
	s.fails(c, jobpod.ReasonRepositoryUnavailable, ".*", "StreamDelete", kopiaArgs("kopia/none", "password", snapshot), nil)
}

func (s *StreamSuite) TestCommandFailures(c *check.C) {
	run := s.fails(c, jobpod.ReasonCommandFailed, ".*exited with code 3", "StreamBackup", command("fail/command", "echo secret-output; exit 3"), nil)
	c.Assert(*run.ExitCode, check.Equals, int32(3))
	s.fails(c, jobpod.ReasonNoDataSaved, ".*sent no data", "StreamBackup", command("fail/empty", "true"), nil)
	s.fails(c, jobpod.ReasonNoDataSaved, ".*sent no data", "StreamBackup", command("fail/socket", "true", "stream: socket"), nil)
	oom := strings.Replace(command("fail/memory", "echo a; tail /dev/zero"), "  env:", "  resources: {limits: {memory: 30Mi}}\n  env:", 1)
	name := s.launch(c, "StreamBackup", oom, nil)
	reason, message := jobpod.ReasonCommandOutOfMemory, ".*ran out of memory"
	if s.finish(c, name).Status.Actions[0].Phases[0].Run.Reason == string(jobpod.ReasonCommandFailed) {
		// Kubernetes sometimes only sees that the command was killed, but not why.
		reason, message = jobpod.ReasonCommandFailed, ".*was killed .exit code 137.. It may have run out of memory"
	}
	s.failed(c, name, reason, message)
	s.fails(c, jobpod.ReasonTimedOut, ".*longer than its timeout", "StreamBackup", command("fail/time", "echo a; sleep 100", "timeout: 5s"), nil)
	if s.canClean {
		for _, path := range []string{"command", "empty", "socket", "memory", "time"} {
			c.Assert(s.stored(c, "fail/"+path), check.Equals, false)
		}
	}
}

func (s *StreamSuite) TestStorageFailures(c *check.C) {
	broken := func(a *crv1alpha1.ActionSpec) { a.Profile.Name = "broken" }
	s.fails(c, jobpod.ReasonUploadFailed, "the storage didn't take the backup.*", "StreamBackup", command("a", "echo a"), broken)
	s.fails(c, jobpod.ReasonDownloadFailed, ".*partly restored", "StreamRestore", command("does/not/exist", "cat"), nil)
	// kando has too little memory to start.
	s.fails(c, jobpod.ReasonKandoFailed, ".*", "StreamBackup", command("a", "echo a", "kandoResources: {limits: {memory: 12Mi}}"), nil)
}

func (s *StreamSuite) TestRefusedRuns(c *check.C) {
	good := command("a", "echo a")
	s.fails(c, jobpod.ReasonInputNotReadable, "the Secret other doesn't exist in the namespace .*", "StreamBackup", strings.Replace(good, "secretKeyRef: {name: orders-db", "secretKeyRef: {name: other", 1), nil)
	s.fails(c, jobpod.ReasonPodRejected, `pod has a field that isn't supported.*hostNetwork.*`, "StreamBackup", good+"\npod: {hostNetwork: true}", nil)
	s.fails(c, jobpod.ReasonPodRejected, "jobNamespace can't be default.*", "StreamBackup", good, func(a *crv1alpha1.ActionSpec) { a.JobNamespace = "default" })
	s.fails(c, jobpod.ReasonPodRejected, ".*namespace of Kanister itself", "StreamBackup", good, func(a *crv1alpha1.ActionSpec) {
		a.JobNamespace, a.Object = s.controller, crv1alpha1.ObjectReference{Kind: "Namespace", Name: s.controller, Namespace: s.controller}
	})
	// Kubernetes itself refuses this one.
	s.fails(c, jobpod.ReasonPodRejected, "Kubernetes refused the pod.*", "StreamBackup", good+"\npod: {priorityClassName: \"\", runtimeClassName: does-not-exist}", nil)

	as := s.finish(c, s.launch(c, "StreamBackup", strings.Replace(good, "echo a", "echo {{ .Time }}", 1), nil))
	c.Assert(as.Status.Error.Message, check.Matches, ".*container.command can't contain templates.*")
}

func (s *StreamSuite) TestPodThatNeverStarts(c *check.C) {
	old := os.Getenv(kube.PodReadyWaitTimeoutEnv)
	defer os.Setenv(kube.PodReadyWaitTimeoutEnv, old) //nolint:errcheck
	c.Assert(os.Setenv(kube.PodReadyWaitTimeoutEnv, "1"), check.IsNil)
	s.fails(c, jobpod.ReasonPodNotStarted, ".*(ImagePull|ImageInspect).* in the container backup", "StreamBackup", strings.Replace(command("a", "echo a"), testToolsImage, "localhost/does/not:exist", 1), nil)
}

// startLong starts a backup that doesn't end by itself, and waits until it runs.
func (s *StreamSuite) startLong(c *check.C) (string, crv1alpha1.PhaseRun) {
	name := s.launch(c, "StreamBackup", command("long", "echo a; exec sleep 1000"), nil)
	as := s.waitFor(c, name, func(as *crv1alpha1.ActionSet) bool {
		run := as.Status.Actions[0].Phases[0].Run
		if run == nil {
			return false
		}
		pod, err := s.cli.CoreV1().Pods(run.Namespace).Get(context.Background(), run.PodName, metav1.GetOptions{})
		return err == nil && pod.Status.Phase == corev1.PodRunning
	})
	return name, *as.Status.Actions[0].Phases[0].Run
}

func (s *StreamSuite) waitUntilGone(c *check.C, run crv1alpha1.PhaseRun) {
	for limit := time.Now().Add(runTimeout); time.Now().Before(limit); time.Sleep(200 * time.Millisecond) {
		if _, err := s.cli.CoreV1().Pods(run.Namespace).Get(context.Background(), run.PodName, metav1.GetOptions{}); err != nil {
			return
		}
	}
	c.Fatalf("The pod %s wasn't deleted", run.PodName)
}

func (s *StreamSuite) TestInterruptedRuns(c *check.C) {
	ctx := context.Background()
	name, run := s.startLong(c)
	c.Assert(s.cli.CoreV1().Pods(run.Namespace).Delete(ctx, run.PodName, metav1.DeleteOptions{}), check.IsNil)
	s.failed(c, name, jobpod.ReasonPodLost, ".*")

	name, run = s.startLong(c)
	c.Assert(s.crCli.ActionSets(s.controller).Delete(ctx, name, metav1.DeleteOptions{}), check.IsNil)
	s.waitUntilGone(c, run)

	// A second controller starts, as it does after the first one crashed.
	name, run = s.startLong(c)
	stop := s.start(c)
	as, err := s.crCli.ActionSets(s.controller).Get(ctx, name, metav1.GetOptions{})
	stop()
	c.Assert(err, check.IsNil)
	c.Assert(as.Status.State, check.Equals, crv1alpha1.StateFailed)
	c.Assert(as.Status.Error.Message, check.Matches, "ControllerRestarted: .*Data may be left at long.*")
	s.waitUntilGone(c, run)
}

// runAction runs an action with more than one phase and returns its status.
func (s *StreamSuite) runAction(c *check.C, action *crv1alpha1.BlueprintAction) *crv1alpha1.ActionSet {
	ctx := context.Background()
	bp, err := s.crCli.Blueprints(s.controller).Create(ctx, &crv1alpha1.Blueprint{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "stream-"},
		Actions:    map[string]*crv1alpha1.BlueprintAction{"run": action},
	}, metav1.CreateOptions{})
	c.Assert(err, check.IsNil)
	as, err := s.crCli.ActionSets(s.controller).Create(ctx, &crv1alpha1.ActionSet{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "stream-"},
		Spec: &crv1alpha1.ActionSetSpec{Actions: []crv1alpha1.ActionSpec{{
			Name:      "run",
			Blueprint: bp.Name,
			Object:    crv1alpha1.ObjectReference{APIVersion: "v1", Resource: "configmaps", Name: "orders-db", Namespace: s.app},
			Profile:   &crv1alpha1.ObjectReference{Name: "storage", Namespace: s.controller},
			Options:   map[string]string{"greeting": "hello"},
		}}},
	}, metav1.CreateOptions{})
	c.Assert(err, check.IsNil)
	return s.finish(c, as.Name)
}

func streamPhase(c *check.C, name, path, script string) crv1alpha1.BlueprintPhase {
	args := map[string]any{}
	c.Assert(yaml.Unmarshal([]byte(command(path, script)), &args), check.IsNil)
	return crv1alpha1.BlueprintPhase{Func: "StreamBackup", Name: name, Args: args}
}

// TestDeferredPhase uses two backups in one action. The deferred one runs even if
// the first one fails.
func (s *StreamSuite) TestDeferredPhase(c *check.C) {
	for _, tc := range []struct {
		name, main, deferred   string
		state                  crv1alpha1.State
		reason, deferredReason jobpod.Reason
	}{
		{name: "good", main: "echo a", deferred: "echo b", state: crv1alpha1.StateComplete},
		{name: "main", main: "exit 3", deferred: "echo b", state: crv1alpha1.StateFailed, reason: jobpod.ReasonCommandFailed},
		{name: "deferred", main: "echo a", deferred: "true", state: crv1alpha1.StateFailed, deferredReason: jobpod.ReasonNoDataSaved},
	} {
		deferred := streamPhase(c, "after", "deferred/"+tc.name+"/after", tc.deferred)
		as := s.runAction(c, &crv1alpha1.BlueprintAction{
			Phases:     []crv1alpha1.BlueprintPhase{streamPhase(c, "main", "deferred/"+tc.name+"/main", tc.main)},
			DeferPhase: &deferred,
		})
		comment := check.Commentf("%s: %+v", tc.name, as.Status)
		// The state can change once more after the first phase has failed.
		as = s.waitFor(c, as.Name, func(as *crv1alpha1.ActionSet) bool {
			run := as.Status.Actions[0].DeferPhase.Run
			return run != nil && run.EndTime != nil
		})
		c.Assert(as.Status.State, check.Equals, tc.state, comment)
		action := as.Status.Actions[0]
		c.Assert(action.Phases[0].Run.Reason, check.Equals, string(tc.reason), comment)
		c.Assert(action.DeferPhase.Run.Reason, check.Equals, string(tc.deferredReason), comment)
		c.Assert(action.DeferPhase.Run.PodName == action.Phases[0].Run.PodName, check.Equals, false)
		if s.canClean {
			c.Assert(s.stored(c, "deferred/"+tc.name+"/main"), check.Equals, tc.reason == "")
			c.Assert(s.stored(c, "deferred/"+tc.name+"/after"), check.Equals, tc.deferredReason == "")
		}
	}
}

// TestParallelRuns makes sure that runs at the same time don't mix up their data.
func (s *StreamSuite) TestParallelRuns(c *check.C) {
	const runs = 6
	for _, function := range []string{"StreamBackup", "StreamRestore"} {
		var names []string
		for i := range runs {
			script := fmt.Sprintf("yes backup-%d | head -c 5000000", i)
			if function == "StreamRestore" {
				script = fmt.Sprintf("cat > /tmp/got; yes backup-%d | head -c 5000000 | cmp - /tmp/got", i)
			}
			names = append(names, s.launch(c, function, command(fmt.Sprintf("parallel/%d", i), script), nil))
		}
		for _, name := range names {
			as := s.finish(c, name)
			c.Assert(as.Status.State, check.Equals, crv1alpha1.StateComplete, check.Commentf("%+v", as.Status))
		}
	}
}
