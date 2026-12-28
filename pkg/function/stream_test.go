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
	"time"

	"gopkg.in/check.v1"
	"sigs.k8s.io/yaml"

	kanister "github.com/kanisterio/kanister/pkg"
	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/jobpod"
	"github.com/kanisterio/kanister/pkg/kandojob"
	"github.com/kanisterio/kanister/pkg/param"
)

// StreamArgsSuite needs no cluster. The functions run in the StreamSuite of the
// controller package.
type StreamArgsSuite struct {
	backup, restore, remove *streamFunc
}

var _ = check.Suite(&StreamArgsSuite{
	backup:  &streamFunc{name: StreamBackupFuncName, operation: kandojob.OperationBackup, stream: jobpod.StreamStdout},
	restore: &streamFunc{name: StreamRestoreFuncName, operation: kandojob.OperationRestore, stream: jobpod.StreamStdin},
	remove:  &streamFunc{name: StreamDeleteFuncName, operation: kandojob.OperationDelete},
})

func streamArgs(c *check.C, text string) map[string]any {
	args := map[string]any{}
	c.Assert(yaml.Unmarshal([]byte(text), &args), check.IsNil)
	return args
}

func (s *StreamArgsSuite) TestValidate(c *check.C) {
	const container = "container: {image: a, command: [b]}\n"
	for text, want := range map[string]string{
		container + "path: a": "",
		container + "path: '{{ .Time }}'\ntimeout: '{{ .Options.t }}'\nstream: socket\npodLabels: {a: b}": "",
		container:                                               ".*path.*",
		"path: a":                                               ".*container.*",
		container + "path: a\nother: b":                         ".*other.*",
		container + "path: a\ntimeout: soon":                    ".*timeout isn't a valid duration.*",
		container + "path: a\ntimeout: 0s":                      ".*timeout isn't a valid duration.*",
		container + "path: a\ntimeout: [1]":                     ".*timeout.*",
		container + "path: a\npodLabels: {'a b': c}":            ".*(?i)label.*",
		container + "path: a\nstream: magic":                    ".*stream must be.*",
		container + "path: a\npod: {hostPID: true}":             ".*hostPID.*",
		"path: a\ncontainer: {image: a, command: ['{{ .x }}']}": ".*can't contain templates.*",
	} {
		for _, f := range []*streamFunc{s.backup, s.restore} {
			err := f.Validate(streamArgs(c, text))
			if want == "" {
				c.Assert(err, check.IsNil, check.Commentf(text))
			} else {
				c.Assert(err, check.ErrorMatches, "(?s)"+want, check.Commentf(text))
			}
		}
	}
}

func (s *StreamArgsSuite) TestValidateKopia(c *check.C) {
	const (
		container = "container: {image: a, command: [b]}\n"
		repo      = "format: kopia\nkopia: {repositoryPath: a, passwordSecret: {name: b, key: c}"
		snap      = ", snapshot: '{{ .ArtifactsIn.x.KopiaSnapshot }}'}\n"
	)
	for _, tc := range []struct {
		f    *streamFunc
		text string
		want string
	}{
		{s.backup, container + repo + "}", ""},
		{s.backup, container + repo + snap, ".*isn't an argument of a backup.*"},
		{s.backup, container + "format: kopia\npath: a", ""},
		{s.backup, container + "format: kopia", ".*needs the argument kopia.*"},
		{s.backup, container + "format: tar\npath: a", ".*format isn't supported.*"},
		{s.backup, container + "format: object\npath: a", ""},
		{s.backup, container + "path: a\nkopia: {}", ".*needs format: kopia.*"},
		{s.backup, container + "format: kopia\nkopia: {password: a}", ".*password.*"},
		{s.restore, container + repo + snap, ""},
		{s.restore, container + repo + "}", ".*kopia.snapshot is required.*"},
		{s.restore, container + "format: kopia\npath: a", ".*needs the argument kopia.*"},
		{s.remove, repo + snap, ""},
		{s.remove, repo + snap + "timeout: 5m", ""},
		{s.remove, repo + "}", ".*kopia.snapshot is required.*"},
		{s.remove, repo + snap + container, ".*container.*"},
		{s.remove, "format: object\nkopia: {}", ".*format isn't supported.*"},
		{s.remove, "format: kopia", ".*kopia.*"},
	} {
		err := tc.f.Validate(streamArgs(c, tc.text))
		if tc.want == "" {
			c.Assert(err, check.IsNil, check.Commentf(tc.text))
		} else {
			c.Assert(err, check.ErrorMatches, "(?s)"+tc.want, check.Commentf(tc.text))
		}
	}
	c.Assert(s.remove.ValidateRawArgs(nil), check.IsNil)
}

func (s *StreamArgsSuite) TestOutput(c *check.C) {
	result := &kandojob.Result{Path: "p", Size: 3, Snapshot: "id"}
	object, kopia := jobpod.Request{}, jobpod.Request{Spec: jobpod.Spec{Kopia: map[string]any{}}}
	for _, tc := range []struct {
		f    *streamFunc
		req  jobpod.Request
		want map[string]any
	}{
		{s.backup, object, map[string]any{"size": int64(3), "path": "p"}},
		{s.backup, kopia, map[string]any{"size": int64(3), "repositoryPath": "p", "kopiaSnapshot": `{"id":"id","logicalSize":3,"physicalSize":0}`}},
		{s.restore, kopia, map[string]any{"size": int64(3)}},
		{s.remove, kopia, map[string]any{}},
	} {
		tc.want[FunctionOutputVersion] = kanister.DefaultVersion
		out, err := tc.f.output(tc.req, result)
		c.Assert(err, check.IsNil)
		c.Assert(out, check.DeepEquals, tc.want)
	}
	_, err := s.backup.output(kopia, &kandojob.Result{})
	c.Assert(err, check.NotNil)
}

func (s *StreamArgsSuite) TestExecRejectsWrongArguments(c *check.C) {
	const good = "path: a\ncontainer: {image: a}\n"
	for text, want := range map[string]string{
		"container: {image: a}":            ".*path.*",
		"container: {image: a}\npath: [1]": ".*path.*",
		good + "timeout: x":                ".*timeout.*",
		good + "podLabels: 1":              ".*podLabels.*",
		good + "podAnnotations: 1":         ".*podAnnotations.*",
	} {
		_, err := s.backup.Exec(context.Background(), param.TemplateParams{}, streamArgs(c, text))
		c.Assert(err, check.ErrorMatches, "(?s)"+want)
	}
	defer os.Setenv("KUBECONFIG", os.Getenv("KUBECONFIG")) //nolint:errcheck
	c.Assert(os.Setenv("KUBECONFIG", "/does/not/exist"), check.IsNil)
	_, err := s.backup.Exec(context.Background(), param.TemplateParams{}, streamArgs(c, good))
	c.Assert(err, check.ErrorMatches, ".*Failed to create Kubernetes client.*")
	p, err := s.backup.ExecutionProgress()
	c.Assert(err, check.IsNil)
	c.Assert(p.ProgressPercent, check.Equals, "100")
}

func (s *StreamArgsSuite) TestLabelsOfTheActionSet(c *check.C) {
	tp := param.TemplateParams{PodLabels: map[string]string{"a": "set", "b": "set"}, PodAnnotations: map[string]string{"c": "set"}}
	labels, annotations, err := podMetadata(tp, streamArgs(c, "podLabels: {a: blueprint}"))
	c.Assert(err, check.IsNil)
	c.Assert(labels, check.DeepEquals, map[string]string{"a": "blueprint", "b": "set"})
	c.Assert(annotations, check.DeepEquals, map[string]string{"c": "set"})
	d, err := timeoutArg(streamArgs(c, "timeout: 2h"))
	c.Assert(err, check.IsNil)
	c.Assert(d, check.Equals, 2*time.Hour)
}

// The webhook can be turned off, so the check for templates runs with the phase.
func (s *StreamArgsSuite) TestTemplatesAreRejectedAtRunTime(c *check.C) {
	bp := crv1alpha1.Blueprint{Actions: map[string]*crv1alpha1.BlueprintAction{"run": {Phases: []crv1alpha1.BlueprintPhase{{
		Name: "p", Func: StreamBackupFuncName, Args: streamArgs(c, "path: a\ncontainer: {image: a, command: [echo, '{{ .Time }}']}"),
	}}}}}
	tp := param.TemplateParams{Time: "now"}
	phases, err := kanister.GetPhases(bp, "run", kanister.DefaultVersion, tp)
	c.Assert(err, check.IsNil)
	_, err = phases[0].Exec(context.Background(), bp, "run", tp)
	c.Assert(err, check.ErrorMatches, ".*can't contain templates.*")
}
