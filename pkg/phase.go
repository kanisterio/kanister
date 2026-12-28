// Copyright 2019 The Kanister Authors.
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

package kanister

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"text/template"
	"time"

	"github.com/Masterminds/semver"
	"github.com/kanisterio/errkit"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/field"
	"github.com/kanisterio/kanister/pkg/ksprig"
	"github.com/kanisterio/kanister/pkg/log"
	"github.com/kanisterio/kanister/pkg/param"
	"github.com/kanisterio/kanister/pkg/utils"
)

var skipRenderFuncs = map[string]bool{
	"wait":   true,
	"waitv2": true,
}

var ErrParsePhaseCondition = errkit.NewSentinelErr("Failed to parse phase condition")
var ErrExecutePhaseCondition = errkit.NewSentinelErr("Failed to execute phase condition")
var ErrPhaseExpressionNotConditional = errkit.NewSentinelErr("Phase condition is not conditional expression")

// Phase is an atomic unit of execution.
type Phase struct {
	name         string
	args         map[string]interface{}
	objects      map[string]crv1alpha1.ObjectReference
	condition    string
	f            Func
	phaseSkipped bool
	skipReason   string
}

// Name returns the name of this phase.
func (p *Phase) Name() string {
	return p.name
}

// Progress return execution progress of the phase.
func (p *Phase) Progress() (crv1alpha1.PhaseProgress, error) {
	if p.phaseSkipped {
		phaseTime := metav1.NewTime(time.Now())
		return crv1alpha1.PhaseProgress{
			ProgressPercent:    "100",
			LastTransitionTime: &phaseTime,
		}, nil
	}
	return p.f.ExecutionProgress()
}

// Objects returns the phase object references
func (p *Phase) Objects() map[string]crv1alpha1.ObjectReference {
	return p.objects
}

// Exec renders the argument templates in this Phase's Func and executes with
// those arguments.
func (p *Phase) Exec(ctx context.Context, bp crv1alpha1.Blueprint, action string, tp param.TemplateParams) (map[string]interface{}, error) {
	// To simplify usage of the phase secrets in phase functions
	tp.CurrentPhase = tp.Phases[p.name]

	phaseShouldBeExecuted, err := p.shouldBeExecuted(tp)
	if err != nil {
		return nil, err
	}
	if !phaseShouldBeExecuted {
		skipReason := fmt.Sprintf("if=`%s` evaluated to false.", p.condition)
		log.WithContext(ctx).Print(fmt.Sprintf("SKIP: phase skipped from execution. %s", skipReason))
		p.phaseSkipped = true
		p.skipReason = skipReason
		return nil, nil
	}

	if p.args == nil {
		// Get the action from Blueprint
		a, ok := bp.Actions[action]
		if !ok {
			return nil, errkit.New(fmt.Sprintf("Action {%s} not found in action map", action))
		}
		// Render the argument templates for the Phase's function
		phases := []crv1alpha1.BlueprintPhase{}
		phases = append(phases, a.Phases...)
		if a.DeferPhase != nil {
			phases = append(phases, *a.DeferPhase)
		}

		err = p.setPhaseArgs(phases, tp)
		if err != nil {
			return nil, err
		}
	}

	// Execute the function
	return p.f.Exec(ctx, tp, p.args)
}

func (p *Phase) PhaseSkipped() bool {
	return p.phaseSkipped
}

func (p *Phase) SkipReason() string {
	return p.skipReason
}

func (p *Phase) setPhaseArgs(phases []crv1alpha1.BlueprintPhase, tp param.TemplateParams) error {
	for _, ap := range phases {
		if ap.Name != p.name {
			continue
		}

		// The webhook makes the same check, but it can be turned off.
		if v, ok := p.f.(RawArgValidator); ok {
			if err := v.ValidateRawArgs(ap.Args); err != nil {
				return errkit.Wrap(err, fmt.Sprintf("Invalid args for function %s", p.f.Name()))
			}
		}

		args, err := renderFuncArgs(ap.Func, ap.Args, tp)
		if err != nil {
			return err
		}

		if err = utils.CheckRequiredArgs(p.f.RequiredArgs(), args); err != nil {
			return errkit.Wrap(err, fmt.Sprintf("Required args missing for function %s", p.f.Name()))
		}

		if err = utils.CheckSupportedArgs(p.f.Arguments(), args); err != nil {
			return errkit.Wrap(err, fmt.Sprintf("Checking supported args for function %s.", p.f.Name()))
		}

		p.args = args
	}
	return nil
}

func (p *Phase) shouldBeExecuted(tp param.TemplateParams) (bool, error) {
	if p.condition == "" {
		return true, nil
	}
	t, parseErr := template.New("config").Option("missingkey=error").Funcs(ksprig.TxtFuncMap()).Parse(p.condition)
	if parseErr != nil {
		return false, errkit.WithCause(parseErr, ErrParsePhaseCondition)
	}

	buf := new(bytes.Buffer)
	execErr := t.Execute(buf, tp)
	if execErr != nil {
		return false, errkit.WithCause(execErr, ErrExecutePhaseCondition)
	}

	evalResult := strings.ToLower(strings.TrimSpace(buf.String()))
	if evalResult != "true" && evalResult != "false" {
		err := errkit.New(fmt.Sprintf("if=`%s` expression is not conditional expression", p.condition))
		return false, errkit.WithCause(err, ErrPhaseExpressionNotConditional)
	}
	return evalResult == "true", nil
}

func renderFuncArgs(
	funcName string,
	args map[string]interface{},
	tp param.TemplateParams) (map[string]interface{}, error) {
	// let wait handle its own go template and jsonpath arguments
	if skipRenderFuncs[strings.ToLower(funcName)] {
		return args, nil
	}

	return param.RenderArgs(args, tp)
}

func GetDeferPhase(bp crv1alpha1.Blueprint, action, version string, tp param.TemplateParams) (*Phase, error) {
	a, ok := bp.Actions[action]
	if !ok {
		return nil, errkit.New(fmt.Sprintf("Action {%s} not found in blueprint actions", action))
	}

	if a.DeferPhase == nil {
		return nil, nil
	}

	regVersion, err := regFuncVersion(a.DeferPhase.Func, version)
	if err != nil {
		return nil, err
	}

	objs, err := param.RenderObjectRefs(a.DeferPhase.ObjectRefs, tp)
	if err != nil {
		return nil, err
	}

	return &Phase{
		name:      a.DeferPhase.Name,
		objects:   objs,
		condition: a.DeferPhase.If,
		f:         funcs[a.DeferPhase.Func][regVersion],
	}, nil
}

func regFuncVersion(f, version string) (semver.Version, error) {
	funcMu.RLock()
	defer funcMu.RUnlock()

	defaultVersion, funcVersion, err := getFunctionVersion(version)
	if err != nil {
		return semver.Version{}, errkit.Wrap(err, "Failed to get function version")
	}

	regVersion := *funcVersion
	if _, ok := funcs[f]; !ok {
		return semver.Version{}, errkit.New(fmt.Sprintf("Requested function {%s} has not been registered", f))
	}
	if _, ok := funcs[f][regVersion]; !ok {
		if funcVersion.Equal(defaultVersion) {
			return semver.Version{}, errkit.New(fmt.Sprintf("Requested function {%s} has not been registered with version {%s}", f, version))
		}
		if _, ok := funcs[f][*defaultVersion]; !ok {
			return semver.Version{}, errkit.New(fmt.Sprintf("Requested function {%s} has not been registered with versions {%s} or {%s}", f, version, DefaultVersion))
		}
		log.Info().Print("Falling back to default version of the function", field.M{"Function": f, "PreferredVersion": version, "FallbackVersion": DefaultVersion})
		return *defaultVersion, nil
	}

	return *funcVersion, nil
}

// GetPhases renders the returns a list of Phases with pre-rendered arguments.
func GetPhases(bp crv1alpha1.Blueprint, action, version string, tp param.TemplateParams) ([]*Phase, error) {
	a, ok := bp.Actions[action]
	if !ok {
		return nil, errkit.New(fmt.Sprintf("Action {%s} not found in action map", action))
	}

	phases := make([]*Phase, 0, len(a.Phases))
	// Check that all requested phases are registered and render object refs
	for _, p := range a.Phases {
		regVersion, err := regFuncVersion(p.Func, version)
		if err != nil {
			return nil, err
		}

		objs, err := param.RenderObjectRefs(p.ObjectRefs, tp)
		if err != nil {
			return nil, err
		}
		phases = append(phases, &Phase{
			name:      p.Name,
			objects:   objs,
			condition: p.If,
			f:         funcs[p.Func][regVersion],
		})
	}
	return phases, nil
}

// Validate gets the provided arguments from a blueprint and calls Validate method of function to validate a function.
func (p *Phase) Validate(args map[string]any) error {
	err := validatePhaseCondition(p.condition)
	if err != nil {
		return err
	}

	return p.f.Validate(args)
}

func getFunctionVersion(version string) (*semver.Version, *semver.Version, error) {
	dv, err := semver.NewVersion(DefaultVersion)
	if err != nil {
		return nil, nil, errkit.Wrap(err, "Failed to parse default function version")
	}
	switch version {
	case DefaultVersion, "":
		return dv, dv, nil
	default:
		fv, err := semver.NewVersion(version)
		if err != nil {
			return nil, nil, errkit.Wrap(err, fmt.Sprintf("Failed to parse function version {%s}", version))
		}
		return dv, fv, nil
	}
}

func validatePhaseCondition(condition string) error {
	if condition == "" {
		return nil
	}

	_, parseErr := template.New("condition").Funcs(ksprig.TxtFuncMap()).Parse(condition)
	if parseErr != nil {
		return errkit.Wrap(parseErr, "Failed to parse phase's 'if' condition")
	}

	return nil
}
