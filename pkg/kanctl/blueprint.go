// Copyright 2022 The Kanister Authors.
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
	"fmt"
	"os"

	"github.com/kanisterio/blueprints"
	"github.com/kanisterio/errkit"

	"github.com/kanisterio/kanister/pkg/app"
	"github.com/kanisterio/kanister/pkg/blueprint/validate"
)

func performBlueprintValidation(p *validateParams) error {
	if p.filename == "" {
		return errkit.New("--name is not supported for blueprint resources, please specify blueprint manifest using -f.")
	}

	// read blueprint from specified file
	bpr, err := blueprints.ReadFromFile(p.filename)
	if err != nil {
		return err
	}
	bp, err := app.ParseBlueprint(bpr)
	if err != nil {
		return err
	}
	if err := validate.Do(bp, p.functionVersion); err != nil {
		return err
	}
	for _, warning := range validate.CredentialWarnings(bp) {
		fmt.Fprintln(os.Stderr, "Warning: "+warning)
	}
	return nil
}
