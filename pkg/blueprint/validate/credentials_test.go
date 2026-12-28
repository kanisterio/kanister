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
	"regexp"

	"gopkg.in/check.v1"
	"sigs.k8s.io/yaml"

	kanister "github.com/kanisterio/kanister/pkg"
	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
)

func (v *ValidateBlueprint) TestCredentialsInTemplate(c *check.C) {
	for text, want := range map[string][]string{
		"echo": nil,
		"{{ .Object.metadata.name }} {{ .Time }}":                                 nil,
		"{{ .Profile.Location.Bucket }}":                                          nil,
		"--profile '{{ toJson .Profile }}'":                                       {".Profile"},
		"{{ .Profile | toJson }}":                                                 {".Profile"},
		"{{ $p := .Profile }}{{ $p.Location.Bucket }}":                            {".Profile"},
		"{{ $.Profile.Credential.KeyPair.ID }} {{ $ }}":                           {".Profile.Credential.KeyPair.ID"},
		"{{ $other.Credential }}":                                                 nil, // It isn't defined.
		"{{ .Secrets.aws.Data.key | toString }}":                                  {".Secrets.aws.Data.key"},
		"{{ .Secrets.aws.Namespace }}/{{.Secrets.a.Name}}":                        nil,
		`{{ index .Phases.dump.Secrets.sql.Data "p" }}`:                           {".Phases.dump.Secrets.sql.Data"},
		`{{ (index .Phases.dump.Secrets "sql").Data }}`:                           {".Phases.dump.Secrets"},
		"{{ if .Profile }}a{{ end }}":                                             nil,
		"{{ if .Secrets }}{{ .Secrets.a.Data }}{{ else }}{{ .Profile }}{{ end }}": {".Secrets.a.Data", ".Profile"},
		"{{ with .Profile }}{{ .Location.Bucket }}{{ end }}":                      nil,
		"{{ with .Profile }}{{ .Credential.KeyPair.Secret }}{{ else }}x{{ end }}": {".Credential.KeyPair.Secret"},
		"{{ range .Secrets.a.Data }}{{ . }}{{ end }}":                             {".Secrets.a.Data"},
		`{{ define "x" }}{{ .Profile }}{{ end }}{{ template "x" . }}`:             {".Profile"},
		"{{ unknown .Profile }}":                                                  {".Profile"},
		"{{ .Profile":                                                             nil,
	} {
		c.Check(credentialsInTemplate(text), check.DeepEquals, want, check.Commentf("%s", text))
	}
}

func (v *ValidateBlueprint) TestCredentialWarnings(c *check.C) {
	const secret = "{{ .Secrets.sql.Data.password }}"
	bp := &crv1alpha1.Blueprint{Actions: map[string]*crv1alpha1.BlueprintAction{
		"none": nil,
		"backup": {
			Phases: []crv1alpha1.BlueprintPhase{
				{Name: "dump", Func: "KubeTask", Args: map[string]any{
					"command": []any{"sh", "-c", "dump " + secret + " | push '{{ toJson .Profile }}'; check " + secret},
				}},
				{Name: "fine", Func: "KubeTask", Args: map[string]any{
					"command": []any{"sh", "-c", "date"}, "image": secret, "count": 1,
					"podOverride": map[string]any{"containers": []any{map[string]any{"env": []any{map[string]any{"value": secret}}}}},
				}},
				{Name: "override", Func: "KubeTask", Args: map[string]any{
					"podOverride": map[string]any{"containers": []any{map[string]any{"args": []any{secret}}}},
				}},
			},
			DeferPhase: &crv1alpha1.BlueprintPhase{Name: "last", Func: "MultiContainerRun", Args: map[string]any{"outputCommand": []any{secret}}},
		},
	}}
	c.Assert(CredentialWarnings(bp), check.DeepEquals, []string{
		"action backup, phase dump: the command contains credentials from .Profile, .Secrets.sql.Data.password. StreamBackup avoids this",
		"action backup, phase last: the command contains credentials from .Secrets.sql.Data.password. StreamBackup avoids this",
		"action backup, phase override: the command contains credentials from .Secrets.sql.Data.password. StreamBackup avoids this",
	})
	c.Assert(CredentialWarnings(&crv1alpha1.Blueprint{}), check.HasLen, 0)
}

func (v *ValidateBlueprint) TestExamplesInTheDocs(c *check.C) {
	text, err := os.ReadFile("../../../docs/job-pods-examples.md")
	c.Assert(err, check.IsNil)
	examples := regexp.MustCompile("(?s)```yaml\n(.*?)```").FindAllSubmatch(text, -1)
	c.Assert(examples, check.HasLen, 3)
	for _, example := range examples {
		bp := &crv1alpha1.Blueprint{}
		c.Assert(yaml.UnmarshalStrict(example[1], bp), check.IsNil)
		c.Assert(bp.Actions, check.HasLen, 3)
		c.Assert(Do(bp, kanister.DefaultVersion), check.IsNil, check.Commentf(bp.Name))
		c.Assert(CredentialWarnings(bp), check.HasLen, 0)
	}
}
