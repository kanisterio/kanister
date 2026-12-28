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

package validate

import (
	"os"
	"path/filepath"
	"regexp"

	"gopkg.in/check.v1"
	"sigs.k8s.io/yaml"

	kanister "github.com/kanisterio/kanister/pkg"
	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
)

const repository = "../../.."

var yamlBlock = regexp.MustCompile("(?s)```yaml\n(actions:.*?)```")

// TestExamples makes sure that Kanister accepts the Blueprints of the demo and those
// in the docs of job pods, and that they follow their own advice.
func (v *ValidateBlueprint) TestExamples(c *check.C) {
	examples := map[string][]byte{}
	files, err := filepath.Glob(filepath.Join(repository, "demo/job-pods/blueprints/*.yaml"))
	c.Assert(err, check.IsNil)
	c.Assert(len(files) > 5, check.Equals, true)
	for _, file := range files {
		examples[filepath.Base(file)], err = os.ReadFile(file)
		c.Assert(err, check.IsNil)
	}
	docs, err := os.ReadFile(filepath.Join(repository, "docs/job-pods.md"))
	c.Assert(err, check.IsNil)
	blocks := yamlBlock.FindAllSubmatch(docs, -1)
	c.Assert(blocks, check.HasLen, 3)
	for _, block := range blocks {
		examples[string(block[1])] = block[1]
	}
	for name, text := range examples {
		comment := check.Commentf("%s", name)
		bp := &crv1alpha1.Blueprint{}
		c.Assert(yaml.UnmarshalStrict(text, bp), check.IsNil, comment)
		c.Assert(Do(bp, kanister.DefaultVersion), check.IsNil, comment)
		// This one shows how Blueprints look without job pods.
		c.Assert(len(CredentialWarnings(bp)) > 0, check.Equals, name == "before.yaml", comment)
	}
}
