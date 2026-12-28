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

package kanctl

import (
	"io"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/check.v1"

	kanister "github.com/kanisterio/kanister/pkg"
)

type BlueprintSuite struct{}

var _ = check.Suite(&BlueprintSuite{})

const testBlueprint = `apiVersion: cr.kanister.io/v1alpha1
kind: Blueprint
metadata: {name: test}
actions:
  backup:
    phases:
    - func: FUNC
      name: dump
      args: {image: a, namespace: b, command: ["push", "{{ toJson .Profile }}"]}
`

func (s *BlueprintSuite) TestValidation(c *check.C) {
	file := filepath.Join(c.MkDir(), "blueprint.yaml")
	validate := func(content string) (string, error) {
		c.Assert(os.WriteFile(file, []byte(content), 0o600), check.IsNil)
		r, w, err := os.Pipe()
		c.Assert(err, check.IsNil)
		stderr := os.Stderr
		os.Stderr = w
		err = performBlueprintValidation(&validateParams{filename: file, functionVersion: kanister.DefaultVersion})
		os.Stderr = stderr
		c.Assert(w.Close(), check.IsNil)
		output, readErr := io.ReadAll(r)
		c.Assert(readErr, check.IsNil)
		return string(output), err
	}
	output, err := validate(replaceFunc("KubeTask"))
	c.Assert(err, check.IsNil)
	c.Assert(output, check.Equals, "Warning: action backup, phase dump: the command contains credentials from .Profile. StreamBackup avoids this\n")
	_, err = validate(replaceFunc("Unknown"))
	c.Assert(err, check.ErrorMatches, "(?s).*Unknown.*")
	_, err = validate("{")
	c.Assert(err, check.NotNil)
	c.Assert(performBlueprintValidation(&validateParams{}), check.ErrorMatches, ".*--name is not supported.*")
	c.Assert(performBlueprintValidation(&validateParams{filename: file + "x"}), check.NotNil)
}

func replaceFunc(name string) string { return strings.Replace(testBlueprint, "FUNC", name, 1) }
