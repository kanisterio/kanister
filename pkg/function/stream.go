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
	"fmt"
	"time"

	"github.com/kanisterio/errkit"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kanister "github.com/kanisterio/kanister/pkg"
	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/jobpod"
	"github.com/kanisterio/kanister/pkg/kandojob"
	"github.com/kanisterio/kanister/pkg/kopia/snapshot"
	"github.com/kanisterio/kanister/pkg/kube"
	"github.com/kanisterio/kanister/pkg/param"
	"github.com/kanisterio/kanister/pkg/progress"
	"github.com/kanisterio/kanister/pkg/utils"
)

const (
	// StreamBackupFuncName gives the function name
	StreamBackupFuncName = "StreamBackup"
	// StreamRestoreFuncName gives the function name
	StreamRestoreFuncName = "StreamRestore"
	// StreamDeleteFuncName gives the function name
	StreamDeleteFuncName = "StreamDelete"

	// StreamArg says how the command and kando exchange the data
	StreamArg = "stream"
	// StreamPathArg is the name of the backup, below the prefix of the profile
	StreamPathArg = "path"
	// StreamTimeoutArg limits how long the pod may run
	StreamTimeoutArg = "timeout"
	// StreamContainerArg describes the container with the command
	StreamContainerArg = "container"
	// StreamPodArg describes the pod
	StreamPodArg = "pod"
	// StreamKandoResourcesArg has the resources of the kando container
	StreamKandoResourcesArg = "kandoResources"
	// StreamFormatArg says how the backup is stored
	StreamFormatArg = "format"
	// StreamKopiaArg names the repository and the snapshot
	StreamKopiaArg = "kopia"

	// StreamFormatObject stores the backup as one object
	StreamFormatObject = "object"
	// StreamFormatKopia stores the backup as a Kopia snapshot
	StreamFormatKopia = "kopia"

	// StreamOutputPath is where the backup was stored
	StreamOutputPath = "path"
	// StreamOutputSize is the number of bytes that the command sent
	StreamOutputSize = "size"
	// StreamOutputRepositoryPath is where the Kopia repository is
	StreamOutputRepositoryPath = "repositoryPath"
	// StreamOutputKopiaSnapshot describes the snapshot
	StreamOutputKopiaSnapshot = "kopiaSnapshot"
)

func init() {
	_ = kanister.Register(&streamFunc{name: StreamBackupFuncName, operation: kandojob.OperationBackup, stream: jobpod.StreamStdout})
	_ = kanister.Register(&streamFunc{name: StreamRestoreFuncName, operation: kandojob.OperationRestore, stream: jobpod.StreamStdin})
	_ = kanister.Register(&streamFunc{name: StreamDeleteFuncName, operation: kandojob.OperationDelete})
}

var (
	_ kanister.Func            = (*streamFunc)(nil)
	_ kanister.RawArgValidator = (*streamFunc)(nil)
)

// streamFunc runs a command in the user's own image. StreamBackup stores what the
// command sends, and StreamRestore gives a backup to the command. StreamDelete
// deletes a Kopia snapshot and needs no command.
type streamFunc struct {
	name      string
	operation kandojob.Operation
	// stream is the default of the stream argument.
	stream          jobpod.Stream
	progressPercent string
}

func (f *streamFunc) Name() string { return f.name }

func (f *streamFunc) RequiredArgs() []string {
	if f.operation == kandojob.OperationDelete {
		return []string{StreamFormatArg, StreamKopiaArg}
	}
	return []string{StreamContainerArg}
}

func (f *streamFunc) Arguments() []string {
	if f.operation == kandojob.OperationDelete {
		return []string{StreamFormatArg, StreamKopiaArg, StreamTimeoutArg}
	}
	return []string{
		StreamArg,
		StreamPathArg,
		StreamFormatArg,
		StreamKopiaArg,
		StreamTimeoutArg,
		StreamContainerArg,
		StreamPodArg,
		StreamKandoResourcesArg,
		PodLabelsArg,
		PodAnnotationsArg,
	}
}

// Validate checks the arguments of a Blueprint, in which values can still be
// templates.
func (f *streamFunc) Validate(args map[string]any) error {
	if err := ValidatePodLabelsAndAnnotations(f.Name(), args); err != nil {
		return err
	}
	if err := utils.CheckSupportedArgs(f.Arguments(), args); err != nil {
		return err
	}
	if err := utils.CheckRequiredArgs(f.RequiredArgs(), args); err != nil {
		return err
	}
	if err := validateTimeout(args); err != nil {
		return err
	}
	if err := f.validateFormat(args); err != nil {
		return err
	}
	if err := f.ValidateRawArgs(args); err != nil {
		return err
	}
	return f.spec(args).Validate()
}

// validateFormat checks the arguments that say where the backup is. The Profile
// isn't known yet, and with a Kopia server the format needs path.
func (f *streamFunc) validateFormat(args map[string]any) error {
	kopiaArg, hasKopia := args[StreamKopiaArg]
	_, hasPath := args[StreamPathArg]
	format, _ := args[StreamFormatArg].(string)
	switch {
	case format == StreamFormatKopia:
		if hasKopia {
			return jobpod.ValidateKopia(f.operation, kopiaArg)
		}
		if f.operation == kandojob.OperationBackup && hasPath {
			return nil
		}
		return errkit.New("format kopia needs the argument kopia")
	case args[StreamFormatArg] != nil && format != StreamFormatObject || f.operation == kandojob.OperationDelete:
		return errkit.New("format isn't supported", "format", args[StreamFormatArg])
	case hasKopia:
		return errkit.New("the argument kopia needs format: kopia")
	case !hasPath:
		return errkit.New("the argument path is required unless format is kopia")
	default:
		return nil
	}
}

// ValidateRawArgs implements kanister.RawArgValidator.
func (f *streamFunc) ValidateRawArgs(args map[string]any) error {
	if f.operation == kandojob.OperationDelete {
		return nil
	}
	return f.spec(args).CheckRaw()
}

func (f *streamFunc) ExecutionProgress() (crv1alpha1.PhaseProgress, error) {
	now := metav1.NewTime(time.Now())
	return crv1alpha1.PhaseProgress{ProgressPercent: f.progressPercent, LastTransitionTime: &now}, nil
}

func (f *streamFunc) Exec(ctx context.Context, tp param.TemplateParams, args map[string]any) (map[string]any, error) {
	req := jobpod.Request{Spec: f.spec(args), Params: tp}
	err := f.validateFormat(args)
	if err != nil {
		return nil, err
	}
	if err = OptArg(args, StreamPathArg, &req.Path, ""); err != nil {
		return nil, err
	}
	return f.run(ctx, args, req)
}

// run adds the arguments that all functions have in common, and starts the job.
func (f *streamFunc) run(ctx context.Context, args map[string]any, req jobpod.Request) (_ map[string]any, err error) {
	f.progressPercent = progress.StartedPercent
	defer func() { f.progressPercent = progress.CompletedPercent }()
	if req.Timeout, err = timeoutArg(args); err != nil {
		return nil, err
	}
	if req.PodLabels, req.PodAnnotations, err = podMetadata(req.Params, args); err != nil {
		return nil, err
	}
	cli, err := kube.NewClient()
	if err != nil {
		return nil, errkit.Wrap(err, "Failed to create Kubernetes client")
	}
	if req.Volume != nil {
		if req.Dynamic, err = kube.NewDynamicClient(); err != nil {
			return nil, errkit.Wrap(err, "Failed to create Kubernetes client")
		}
	}
	result, err := jobpod.Run(ctx, cli, req)
	if err != nil {
		return nil, err
	}
	return f.output(req, result)
}

func (f *streamFunc) output(req jobpod.Request, result *kandojob.Result) (map[string]any, error) {
	output := map[string]any{FunctionOutputVersion: kanister.DefaultVersion}
	if f.operation == kandojob.OperationDelete {
		return output, nil
	}
	output[StreamOutputSize] = result.Size
	if f.operation.IsRestore() {
		return output, nil
	}
	if req.Kopia == nil {
		output[StreamOutputPath] = result.Path
		return output, nil
	}
	info, err := snapshot.MarshalKopiaSnapshot(&snapshot.SnapshotInfo{ID: result.Snapshot, LogicalSize: result.Size})
	if err != nil {
		return nil, err
	}
	output[StreamOutputRepositoryPath], output[StreamOutputKopiaSnapshot] = result.Path, info
	return output, nil
}

func (f *streamFunc) spec(args map[string]any) jobpod.Spec {
	stream := f.stream
	if s, ok := args[StreamArg]; ok {
		stream = jobpod.Stream(fmt.Sprint(s))
	}
	var kopiaArg any
	if args[StreamFormatArg] == StreamFormatKopia {
		// The settings can be empty if the Profile has a server.
		if kopiaArg = args[StreamKopiaArg]; kopiaArg == nil {
			kopiaArg = map[string]any{}
		}
	}
	return jobpod.Spec{
		Operation:      f.operation,
		Stream:         stream,
		Container:      args[StreamContainerArg],
		Pod:            args[StreamPodArg],
		KandoResources: args[StreamKandoResourcesArg],
		Kopia:          kopiaArg,
	}
}

// validateTimeout checks a timeout that can still be a template.
func validateTimeout(args map[string]any) error {
	if t, ok := args[StreamTimeoutArg].(string); ok && jobpod.IsTemplate(t) {
		return nil
	}
	_, err := timeoutArg(args)
	return err
}

// timeoutArg returns 0 if there is no timeout.
func timeoutArg(args map[string]any) (time.Duration, error) {
	var t string
	if err := OptArg(args, StreamTimeoutArg, &t, ""); err != nil {
		return 0, err
	}
	if t == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(t)
	if err == nil && d <= 0 {
		err = errkit.New("a timeout has to be more than zero")
	}
	return d, errkit.Wrap(err, "timeout isn't a valid duration")
}

// podMetadata returns the labels and annotations from the Blueprint and the
// ActionSet. Those of the Blueprint win, as they do in the other functions.
func podMetadata(tp param.TemplateParams, args map[string]any) (labels, annotations map[string]string, err error) {
	var bpLabels, bpAnnotations map[string]string
	if err := OptArg(args, PodLabelsArg, &bpLabels, nil); err != nil {
		return nil, nil, err
	}
	if err := OptArg(args, PodAnnotationsArg, &bpAnnotations, nil); err != nil {
		return nil, nil, err
	}
	return ActionSetLabels(tp.PodLabels).MergeBPLabels(bpLabels), ActionSetAnnotations(tp.PodAnnotations).MergeBPAnnotations(bpAnnotations), nil
}
