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

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kanisterio/errkit"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/field"
	"github.com/kanisterio/kanister/pkg/jobpod"
	"github.com/kanisterio/kanister/pkg/kandojob"
	"github.com/kanisterio/kanister/pkg/log"
	"github.com/kanisterio/kanister/pkg/param"
	"github.com/kanisterio/kanister/pkg/reconcile"
)

// oldPodsInterval is how often the controller looks for old job pods.
const oldPodsInterval = time.Minute

// recordRuns returns a context in which the runs of a phase are recorded in the
// status of the ActionSet.
func (c *Controller) recordRuns(ctx context.Context, as *crv1alpha1.ActionSet, aIDX int, phase string, tp *param.TemplateParams) context.Context {
	return jobpod.WithReporter(ctx, func(ctx context.Context, run crv1alpha1.PhaseRun) error {
		if run.Namespace != "" {
			c.jobNamespaces.Store(run.Namespace, true)
		}
		if run.EndTime != nil {
			c.countRun(run, tp.Target.Namespace)
			c.appEvent(ctx, run, targetReference(tp.Target, tp.Object))
		}
		return reconcile.ActionSet(ctx, c.crClient.CrV1alpha1(), as.Namespace, as.Name, func(ras *crv1alpha1.ActionSet) error {
			for _, p := range phasesOf(&ras.Status.Actions[aIDX]) {
				if p.Name == phase {
					p.Run = &run
				}
			}
			return nil
		})
	})
}

// phasesOf returns the phases of an action, including the deferred one.
func phasesOf(a *crv1alpha1.ActionStatus) []*crv1alpha1.Phase {
	phases := make([]*crv1alpha1.Phase, 0, len(a.Phases)+1)
	for i := range a.Phases {
		phases = append(phases, &a.Phases[i])
	}
	return append(phases, &a.DeferPhase)
}

// logRunError reports a failed run on the ActionSet. Other errors can contain the
// output of a container, but a RunError never does.
func (c *Controller) logRunError(ctx context.Context, err *jobpod.RunError, as *crv1alpha1.ActionSet) {
	log.WithContext(ctx).Print("Failed to execute phase", field.M{"Reason": string(err.Reason)})
	o := as.DeepCopy()
	setObjectKind(o)
	c.recorder.Event(o, corev1.EventTypeWarning, string(err.Reason), err.Message)
}

func (c *Controller) countRun(run crv1alpha1.PhaseRun, appNamespace string) {
	if c.metrics == nil {
		return
	}
	result := ActionSetCounterVecLabelResSuccess
	if run.Reason != "" {
		result = ActionSetCounterVecLabelResFailure
	}
	c.metrics.jobRuns.WithLabelValues(run.Operation, result, run.Reason).Inc()
	c.recordGoodBackup(run, appNamespace)
}

// recordGoodBackup remembers when the last good backup of an app ended.
func (c *Controller) recordGoodBackup(run crv1alpha1.PhaseRun, appNamespace string) {
	if c.metrics == nil || !isGoodBackup(run) {
		return
	}
	c.metrics.lastBackupMu.Lock()
	defer c.metrics.lastBackupMu.Unlock()
	end := run.EndTime.Time
	if !end.After(c.metrics.lastBackupTimes[appNamespace]) {
		return
	}
	c.metrics.lastBackupTimes[appNamespace] = end
	c.metrics.lastBackup.WithLabelValues(appNamespace).Set(float64(end.Unix()))
}

func isGoodBackup(run crv1alpha1.PhaseRun) bool {
	return kandojob.Operation(run.Operation).IsBackup() && run.EndTime != nil && run.Reason == ""
}

// targetReference refers to the object of an action. The object itself is only
// known while the action runs.
func targetReference(target crv1alpha1.ObjectReference, object map[string]any) *corev1.ObjectReference {
	ref := &corev1.ObjectReference{Kind: target.Kind, Name: target.Name, Namespace: target.Namespace}
	if kind, ok := object["kind"].(string); ok {
		ref.Kind = kind
	}
	if version, ok := object["apiVersion"].(string); ok {
		ref.APIVersion = version
	}
	if meta, ok := object["metadata"].(map[string]any); ok {
		if uid, ok := meta["uid"].(string); ok {
			ref.UID = types.UID(uid)
		}
	}
	return ref
}

// appEvent tells the owner of an app that a run failed. They can't see anything
// else of it. If Kanister isn't allowed to create the event, there is none.
func (c *Controller) appEvent(ctx context.Context, run crv1alpha1.PhaseRun, target *corev1.ObjectReference) {
	if run.Reason == "" || target.Namespace == "" {
		return
	}
	settings, err := jobpod.LoadSettings()
	if err != nil {
		log.Error().WithContext(ctx).WithError(err).Print("No event was created for a failed job")
		return
	}
	if !settings.AppEventsEnabled() {
		return
	}
	c.recorder.Event(target, corev1.EventTypeWarning, run.Reason, fmt.Sprintf("Kanister %s failed: %s", run.Operation, run.Reason))
}

// recoverRuns looks at the ActionSets from before the controller started. It marks
// those that were interrupted during a job as failed, because nothing continues
// them, and it finds the last good backups.
func (c *Controller) recoverRuns(ctx context.Context, namespace string) error {
	list, err := c.crClient.CrV1alpha1().ActionSets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return errkit.Wrap(err, "Failed to list ActionSets")
	}
	for i := range list.Items {
		as := &list.Items[i]
		if as.Status == nil {
			continue
		}
		runs := 0
		for j := range as.Status.Actions {
			a := &as.Status.Actions[j]
			for _, p := range phasesOf(a) {
				if p.Run == nil {
					continue
				}
				runs++
				c.jobNamespaces.Store(p.Run.Namespace, true)
				c.recordGoodBackup(*p.Run, a.Object.Namespace)
			}
		}
		if runs == 0 || as.Status.State != crv1alpha1.StateRunning {
			continue
		}
		if err := c.failInterrupted(ctx, as); err != nil {
			log.Error().WithContext(ctx).WithError(err).Print("An interrupted ActionSet couldn't be cleaned up", field.M{"ActionSet": as.GetName()})
		}
	}
	return nil
}

func (c *Controller) failInterrupted(ctx context.Context, as *crv1alpha1.ActionSet) error {
	type interruption struct {
		run    crv1alpha1.PhaseRun
		target crv1alpha1.ObjectReference
	}
	var interrupted []interruption
	end := metav1.Now()
	err := reconcile.ActionSet(ctx, c.crClient.CrV1alpha1(), as.Namespace, as.Name, func(ras *crv1alpha1.ActionSet) error {
		// This function runs again if someone else changes the ActionSet.
		interrupted = nil
		var paths []string
		for i := range ras.Status.Actions {
			a := &ras.Status.Actions[i]
			for _, p := range phasesOf(a) {
				if p.State == crv1alpha1.StateRunning {
					p.State = crv1alpha1.StateFailed
				}
				if p.Run == nil || p.Run.EndTime != nil {
					continue
				}
				p.State = crv1alpha1.StateFailed
				p.Run.EndTime = &end
				p.Run.Reason = string(jobpod.ReasonControllerRestarted)
				if kandojob.Operation(p.Run.Operation).IsBackup() {
					// It can even be a complete backup.
					p.Run.LeftBehind = true
					paths = append(paths, p.Run.Path)
				}
				interrupted = append(interrupted, interruption{run: *p.Run, target: a.Object})
			}
		}
		message := fmt.Sprintf("%s: the controller stopped before the ActionSet was finished", jobpod.ReasonControllerRestarted)
		if len(paths) > 0 {
			message += fmt.Sprintf(". Data may be left at %s and has to be removed", strings.Join(paths, ", "))
		}
		ras.Status.State = crv1alpha1.StateFailed
		ras.Status.Progress.RunningPhase = ""
		ras.Status.Error = crv1alpha1.Error{Message: message}
		return nil
	})
	if err != nil {
		return err
	}
	log.WithContext(ctx).Print("An ActionSet was interrupted", field.M{"ActionSet": as.GetName(), "Reason": string(jobpod.ReasonControllerRestarted)})
	var errs []error
	for _, i := range interrupted {
		c.countRun(i.run, i.target.Namespace)
		c.appEvent(ctx, i.run, targetReference(i.target, nil))
		if err := jobpod.CleanupInterrupted(ctx, c.clientset, c.dynClient, i.run, i.target.Namespace); err != nil {
			errs = append(errs, errkit.Wrap(err, "Failed to delete the job pod", "pod", i.run.PodName))
		}
	}
	return errors.Join(errs...)
}

// deleteOldPods deletes the pods of failed jobs once they are old enough. It
// returns when ctx is canceled.
func (c *Controller) deleteOldPods(ctx context.Context, interval time.Duration) {
	for {
		if settings, err := jobpod.LoadSettings(); err == nil && settings.Namespace != "" {
			c.jobNamespaces.Store(settings.Namespace, true)
		}
		c.jobNamespaces.Range(func(namespace, _ any) bool {
			if err := jobpod.DeleteOldPods(ctx, c.clientset, namespace.(string)); err != nil {
				log.Error().WithContext(ctx).WithError(err).Print("Old job pods couldn't be deleted", field.M{"Namespace": namespace.(string)})
			}
			return ctx.Err() == nil
		})
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}
