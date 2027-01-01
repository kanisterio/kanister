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

package function

import (
	"context"
	"os"

	"gopkg.in/check.v1"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/log"
	"github.com/kanisterio/kanister/pkg/param"
)

// DataAllPodsSuite checks which pods BackupDataAll and RestoreDataAll accept.
// It needs neither a cluster nor an object store.
type DataAllPodsSuite struct{}

var _ = check.Suite(&DataAllPodsSuite{})

const threePodsBackupInfo = `{
	"db-0": {"PodName": "db-0", "BackupID": "a0"},
	"db-1": {"PodName": "db-1", "BackupID": "a1"},
	"db-2": {"PodName": "db-2", "BackupID": "a2"}
}`

func dataAllTemplateParams(replicas int64, runningPods ...string) param.TemplateParams {
	return param.TemplateParams{
		StatefulSet: &param.StatefulSetParams{Name: "db", Namespace: "ns", Pods: runningPods},
		Object:      map[string]interface{}{"spec": map[string]interface{}{"replicas": replicas}},
		Profile: &param.Profile{
			Location:   crv1alpha1.Location{Type: crv1alpha1.LocationTypeS3Compliant, Bucket: "bucket"},
			Credential: param.Credential{Type: param.CredentialTypeKeyPair, KeyPair: &param.KeyPair{ID: "id", Secret: "secret"}},
		},
	}
}

// deploymentTemplateParams describes a Deployment whose params list only the
// running pods of its newest revision, as in the middle of a rolling update.
func deploymentTemplateParams(replicas int64, runningPods ...string) param.TemplateParams {
	tp := dataAllTemplateParams(replicas)
	tp.StatefulSet = nil
	tp.Deployment = &param.DeploymentParams{Name: "db", Namespace: "ns", Pods: runningPods}
	return tp
}

// captureLog sends the log to a file until the function it returns is called,
// which returns what was logged.
func captureLog(c *check.C) func() string {
	stderr := os.Stderr
	f, err := os.CreateTemp(c.MkDir(), "log")
	c.Assert(err, check.IsNil)
	os.Stderr = f
	c.Assert(log.SetOutput(log.StderrSink), check.IsNil)
	return func() string {
		os.Stderr = stderr
		c.Assert(log.SetOutput(log.StderrSink), check.IsNil)
		c.Assert(f.Close(), check.IsNil)
		logged, err := os.ReadFile(f.Name())
		c.Assert(err, check.IsNil)
		return string(logged)
	}
}

func (s *DataAllPodsSuite) TestBackupDataAllRefusesToLeaveOutPods(c *check.C) {
	args := map[string]interface{}{
		BackupDataAllNamespaceArg:            "ns",
		BackupDataAllContainerArg:            "db",
		BackupDataAllIncludePathArg:          "/data",
		BackupDataAllBackupArtifactPrefixArg: "bucket/prefix",
		BackupDataAllFailOnMissingPodsArg:    true,
	}
	c.Assert((&backupDataAllFunc{}).Validate(args), check.IsNil)
	for _, tc := range []struct {
		tp  param.TemplateParams
		err string
	}{
		{tp: dataAllTemplateParams(0), err: "No pods to back up.*"},
		{tp: deploymentTemplateParams(3), err: "No pods to back up.*"},
		{tp: dataAllTemplateParams(3, "db-0", "db-1"), err: "Only 2 of 3 pods were running when the action started: db-0 db-1.*"},
	} {
		_, err := (&backupDataAllFunc{}).Exec(context.Background(), tc.tp, args)
		c.Check(err, check.ErrorMatches, tc.err)
	}
}

func (s *DataAllPodsSuite) TestBackupDataAllPods(c *check.C) {
	for _, tc := range []struct {
		podsArg  string
		tp       param.TemplateParams
		expected []string
	}{
		{tp: dataAllTemplateParams(2, "db-0", "db-1"), expected: []string{"db-0", "db-1"}},
		// The workload is being scaled down
		{tp: dataAllTemplateParams(1, "db-0", "db-1"), expected: []string{"db-0", "db-1"}},
		// A Deployment's other pods can be healthy ones of the older revision
		{tp: deploymentTemplateParams(3, "db-x", "db-y"), expected: []string{"db-x", "db-y"}},
		// The blueprint asks for some of the pods only
		{podsArg: " db-0", tp: dataAllTemplateParams(3, "db-0", "db-1"), expected: []string{"db-0"}},
		{podsArg: "db-0 db-1", tp: param.TemplateParams{}, expected: []string{"db-0", "db-1"}},
	} {
		args := map[string]interface{}{BackupDataAllPodsArg: tc.podsArg, BackupDataAllFailOnMissingPodsArg: true}
		pods, err := backupDataAllPods(context.Background(), args, tc.tp)
		c.Check(err, check.IsNil)
		c.Check(pods, check.DeepEquals, tc.expected)
	}
	// What "{{ range .StatefulSet.Pods }} {{.}}{{end}} " gives without pods
	args := map[string]interface{}{BackupDataAllPodsArg: " ", BackupDataAllFailOnMissingPodsArg: true}
	_, err := backupDataAllPods(context.Background(), args, dataAllTemplateParams(3))
	c.Check(err, check.ErrorMatches, "No pods to back up.*")
}

// Without failOnMissingPods the backup goes on, and the log says so
func (s *DataAllPodsSuite) TestBackupDataAllLogsMissingPods(c *check.C) {
	for _, tc := range []struct {
		podsArg  string
		tp       param.TemplateParams
		expected []string
		logged   string
	}{
		{tp: dataAllTemplateParams(3, "db-0", "db-1"), expected: []string{"db-0", "db-1"},
			logged: "(?s).*WARNING: Only 2 of 3 pods were running when the action started: db-0 db-1\\. The phase goes on.*"},
		{tp: dataAllTemplateParams(3), logged: "(?s).*WARNING: No pods to back up.*"},
		{tp: deploymentTemplateParams(3), logged: "(?s).*WARNING: No pods to back up.*"},
		{podsArg: " ", tp: dataAllTemplateParams(3), expected: []string{}, logged: "(?s).*WARNING: No pods to back up.*"},
		// Nothing is left out
		{tp: dataAllTemplateParams(2, "db-0", "db-1"), expected: []string{"db-0", "db-1"}, logged: ""},
		{podsArg: "db-0", tp: dataAllTemplateParams(3, "db-0", "db-1"), expected: []string{"db-0"}, logged: ""},
	} {
		args := map[string]interface{}{BackupDataAllPodsArg: tc.podsArg, BackupDataAllFailOnMissingPodsArg: false}
		logged := captureLog(c)
		pods, err := backupDataAllPods(context.Background(), args, tc.tp)
		c.Check(logged(), check.Matches, tc.logged)
		c.Check(err, check.IsNil)
		c.Check(pods, check.DeepEquals, tc.expected)
	}
}

// A blueprint that does not set failOnMissingPods gets the default
func (s *DataAllPodsSuite) TestFailOnMissingPodsDefault(c *check.C) {
	logged := captureLog(c)
	_, err := backupDataAllPods(context.Background(), nil, dataAllTemplateParams(3, "db-0", "db-1"))
	c.Check(err != nil, check.Equals, dataAllFailOnMissingPodsDefault)
	c.Check(logged() != "", check.Equals, !dataAllFailOnMissingPodsDefault)

	backupInfo := map[string]BackupInfo{"db-0": {BackupID: "a0"}, "db-1": {BackupID: "a1"}}
	logged = captureLog(c)
	err = validateRestoreAllPods(context.Background(), nil, []string{"db-1"}, backupInfo, dataAllTemplateParams(2))
	c.Check(err != nil, check.Equals, dataAllFailOnMissingPodsDefault)
	c.Check(logged() != "", check.Equals, !dataAllFailOnMissingPodsDefault)
}

// An ActionSet can set the argument through its options, which are strings
func (s *DataAllPodsSuite) TestFailOnMissingPodsFromOptions(c *check.C) {
	// The same name in both functions
	c.Assert(BackupDataAllFailOnMissingPodsArg, check.Equals, RestoreDataAllFailOnMissingPodsArg)
	blueprintArgs := map[string]interface{}{
		RestoreDataAllFailOnMissingPodsArg: `{{ index .Options "failOnMissingPods" | default "false" }}`,
	}
	backupInfo := map[string]BackupInfo{"db-0": {BackupID: "a0"}, "db-1": {BackupID: "a1"}}
	for _, tc := range []struct {
		options map[string]string
		fails   bool
	}{
		{options: map[string]string{"failOnMissingPods": "true"}, fails: true},
		{options: map[string]string{"failOnMissingPods": "false"}, fails: false},
		{options: nil, fails: false},
	} {
		tp := dataAllTemplateParams(2)
		tp.Options = tc.options
		args, err := param.RenderArgs(blueprintArgs, tp)
		c.Assert(err, check.IsNil)
		logged := captureLog(c)
		err = validateRestoreAllPods(context.Background(), args, []string{"db-1"}, backupInfo, tp)
		c.Check(err != nil, check.Equals, tc.fails, check.Commentf("%+v: %v", tc, err))
		c.Check(logged() != "", check.Equals, !tc.fails)

		logged = captureLog(c)
		_, err = backupDataAllPods(context.Background(), args, dataAllTemplateParams(2, "db-1"))
		c.Check(err != nil, check.Equals, tc.fails, check.Commentf("%+v: %v", tc, err))
		c.Check(logged() != "", check.Equals, !tc.fails)
	}
}

func (s *DataAllPodsSuite) TestRestoreDataAllRefusesBeforeRestoring(c *check.C) {
	for _, tc := range []struct {
		podsArg string
		tp      param.TemplateParams
		err     string
	}{
		{tp: dataAllTemplateParams(0), err: "No pods to restore.*"},
		{tp: deploymentTemplateParams(3), err: "No pods to restore.*"},
		{tp: dataAllTemplateParams(3, "db-1"), err: "Pods in the backup were not running when the action started: db-0 db-2.*"},
		// db-3 and db-4 were added after the backup
		{tp: dataAllTemplateParams(5, "db-0", "db-1", "db-2", "db-3", "db-4"), err: "The backup has no data for pods: db-3 db-4.*"},
		{podsArg: "db-0 db-3", tp: dataAllTemplateParams(4, "db-0", "db-3"), err: "The backup has no data for pods: db-3.*"},
		{tp: deploymentTemplateParams(1, "db-x"), err: "The backup has no data for pods: db-x.*"},
	} {
		args := map[string]interface{}{
			RestoreDataAllNamespaceArg:            "ns",
			RestoreDataAllImageArg:                "image",
			RestoreDataAllBackupArtifactPrefixArg: "bucket/prefix",
			RestoreDataAllBackupInfo:              threePodsBackupInfo,
			RestoreDataAllPodsArg:                 tc.podsArg,
			RestoreDataAllFailOnMissingPodsArg:    true,
		}
		c.Assert((&restoreDataAllFunc{}).Validate(args), check.IsNil)
		_, err := (&restoreDataAllFunc{}).Exec(context.Background(), tc.tp, args)
		c.Check(err, check.ErrorMatches, tc.err)
	}
}

func (s *DataAllPodsSuite) TestValidateRestoreAllPods(c *check.C) {
	backupInfo := map[string]BackupInfo{"db-0": {BackupID: "a0"}, "db-1": {BackupID: "a1"}}
	for _, tc := range []struct {
		podsArg string
		pods    []string
		tp      param.TemplateParams
		ok      bool
	}{
		{pods: []string{"db-0", "db-1"}, tp: dataAllTemplateParams(2), ok: true},
		{pods: []string{"db-0"}, tp: dataAllTemplateParams(2), ok: false},
		// The workload was scaled down after the backup
		{pods: []string{"db-0"}, tp: dataAllTemplateParams(1), ok: true},
		// The pods of a Deployment mount the same volumes
		{pods: []string{"db-0"}, tp: deploymentTemplateParams(2), ok: true},
		// The blueprint asks for some of the pods only
		{podsArg: "db-0", pods: []string{"db-0"}, tp: dataAllTemplateParams(2), ok: true},
		{podsArg: " ", tp: dataAllTemplateParams(2), ok: false},
	} {
		args := map[string]interface{}{RestoreDataAllPodsArg: tc.podsArg, RestoreDataAllFailOnMissingPodsArg: true}
		err := validateRestoreAllPods(context.Background(), args, tc.pods, backupInfo, tc.tp)
		c.Check(err == nil, check.Equals, tc.ok, check.Commentf("%+v: %v", tc, err))
	}
}

// Without failOnMissingPods the restore goes on, and the log says so. A pod
// that the backup has no data for still fails.
func (s *DataAllPodsSuite) TestRestoreDataAllLogsMissingPods(c *check.C) {
	backupInfo := map[string]BackupInfo{"db-0": {BackupID: "a0"}, "db-1": {BackupID: "a1"}, "db-2": {BackupID: "a2"}}
	for _, tc := range []struct {
		podsArg string
		pods    []string
		tp      param.TemplateParams
		logged  string
		err     string
	}{
		{pods: []string{"db-1"}, tp: dataAllTemplateParams(3),
			logged: "(?s).*WARNING: Pods in the backup were not running when the action started: db-0 db-2\\. The phase goes on.*"},
		{tp: dataAllTemplateParams(0), logged: "(?s).*WARNING: No pods to restore.*"},
		{tp: deploymentTemplateParams(3), logged: "(?s).*WARNING: No pods to restore.*"},
		{podsArg: " ", tp: dataAllTemplateParams(3), logged: "(?s).*WARNING: No pods to restore.*"},
		// Nothing is left out
		{pods: []string{"db-0", "db-1", "db-2"}, tp: dataAllTemplateParams(3)},
		{podsArg: "db-0", pods: []string{"db-0"}, tp: dataAllTemplateParams(3)},
		// db-3 was added after the backup
		{pods: []string{"db-0", "db-3"}, tp: dataAllTemplateParams(4), err: "The backup has no data for pods: db-3.*"},
	} {
		args := map[string]interface{}{RestoreDataAllPodsArg: tc.podsArg, RestoreDataAllFailOnMissingPodsArg: false}
		logged := captureLog(c)
		err := validateRestoreAllPods(context.Background(), args, tc.pods, backupInfo, tc.tp)
		c.Check(logged(), check.Matches, tc.logged, check.Commentf("%+v", tc))
		if tc.err == "" {
			c.Check(err, check.IsNil)
		} else {
			c.Check(err, check.ErrorMatches, tc.err)
		}
	}
}
