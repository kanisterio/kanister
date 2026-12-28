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
	backup, restore *streamFunc
}

var _ = check.Suite(&StreamArgsSuite{
	backup:  &streamFunc{name: StreamBackupFuncName, operation: kandojob.OperationBackup, stream: jobpod.StreamStdout},
	restore: &streamFunc{name: StreamRestoreFuncName, operation: kandojob.OperationRestore, stream: jobpod.StreamStdin},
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

func (s *StreamArgsSuite) TestExecRejectsWrongArguments(c *check.C) {
	const good = "path: a\ncontainer: {image: a}\n"
	for text, want := range map[string]string{
		"container: {image: a}":    ".*path.*",
		good + "timeout: x":        ".*timeout.*",
		good + "podLabels: 1":      ".*podLabels.*",
		good + "podAnnotations: 1": ".*podAnnotations.*",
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
