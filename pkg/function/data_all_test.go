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

	"gopkg.in/check.v1"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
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

func (s *DataAllPodsSuite) TestBackupDataAllRefusesToLeaveOutPods(c *check.C) {
	args := map[string]interface{}{
		BackupDataAllNamespaceArg:            "ns",
		BackupDataAllContainerArg:            "db",
		BackupDataAllIncludePathArg:          "/data",
		BackupDataAllBackupArtifactPrefixArg: "bucket/prefix",
	}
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
		pods, err := backupDataAllPods(tc.podsArg, tc.tp)
		c.Check(err, check.IsNil)
		c.Check(pods, check.DeepEquals, tc.expected)
	}
	// What "{{ range .StatefulSet.Pods }} {{.}}{{end}} " gives without pods
	_, err := backupDataAllPods(" ", dataAllTemplateParams(3))
	c.Check(err, check.ErrorMatches, "No pods to back up.*")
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
		}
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
		args := map[string]interface{}{RestoreDataAllPodsArg: tc.podsArg}
		err := validateRestoreAllPods(args, tc.pods, backupInfo, tc.tp)
		c.Check(err == nil, check.Equals, tc.ok, check.Commentf("%+v: %v", tc, err))
	}
}
