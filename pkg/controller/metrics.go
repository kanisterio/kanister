// Copyright 2023 The Kanister Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"errors"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/kanisterio/kanister/pkg/jobpod"
	"github.com/kanisterio/kanister/pkg/kandojob"
	kanistermetrics "github.com/kanisterio/kanister/pkg/metrics"
)

// metrics encapsulates all the prometheus metrics that controller
// needs to own.
type metrics struct {
	actionSetResolutionCounterVec prometheus.CounterVec
	// jobRuns counts the job pods of functions such as StreamBackup.
	jobRuns *prometheus.CounterVec
	// lastBackup is when the last good backup of an app ended. There is no
	// value for an app without one, so an alert has to look for that too.
	lastBackup      *prometheus.GaugeVec
	lastBackupMu    sync.Mutex
	lastBackupTimes map[string]time.Time
}

const (
	ActionSetCounterVecLabelRes        = "resolution"
	ActionSetCounterVecLabelResSuccess = "success"
	ActionSetCounterVecLabelResFailure = "failure"
)

const (
	ActionTypeBackup            = "backup"
	ActionTypeRestore           = "restore"
	ActionTypeDelete            = "delete"
	ActionTypeBackupToServer    = "backupToServer"
	ActionTypeRestoreFromServer = "restoreFromServer"
	ActionTypeBeforeBackup      = "before-backup"
	ActionTypeOnSuccess         = "on-success"
	ActionTypeOnFailure         = "on-failure"
	ActionTypePreRestore        = "pre-restore"
	ActionTypePostRestore       = "post-restore"
	ActionTypePostRestoreFailed = "post-restore-failed"
	ActionTypeBackupPrehook     = "backupPrehook"
	ActionTypeBackupPosthook    = "backupPosthook"
	ActionTypeBackupOther       = "other"
)

var knownActionsList = map[string]bool{
	ActionTypeBackup:            true,
	ActionTypeRestore:           true,
	ActionTypeDelete:            true,
	ActionTypeBackupToServer:    true,
	ActionTypeRestoreFromServer: true,
	ActionTypeBeforeBackup:      true,
	ActionTypeOnSuccess:         true,
	ActionTypeOnFailure:         true,
	ActionTypePreRestore:        true,
	ActionTypePostRestore:       true,
	ActionTypePostRestoreFailed: true,
	ActionTypeBackupPrehook:     true,
	ActionTypeBackupPosthook:    true,
}

func getActionTypeBucket(aType string) string {
	actionTypeBucket := ActionTypeBackupOther
	if _, ok := knownActionsList[aType]; ok {
		actionTypeBucket = aType
	}
	return actionTypeBucket
}

// getActionSetCounterVecLabels builds a new BoundedLabel list to construct
// the labels permutations for the prometheus metric.
func getActionSetCounterVecLabels() []kanistermetrics.BoundedLabel {
	bl := make([]kanistermetrics.BoundedLabel, 1)
	bl[0] = kanistermetrics.BoundedLabel{
		LabelName: ActionSetCounterVecLabelRes,
		LabelValues: []string{
			ActionSetCounterVecLabelResSuccess,
			ActionSetCounterVecLabelResFailure,
		},
	}
	return bl
}

// newMetrics constructs a new metrics object that encapsulates all the
// prometheus metric objects that the controller package needs to own.
func newMetrics(reg prometheus.Registerer) *metrics {
	actionSetCounterOpts := prometheus.CounterOpts{
		Name: "kanister_action_set_resolutions_total",
		Help: "Total number of action set resolutions",
	}
	actionSetResolutionCounterVec := kanistermetrics.InitCounterVec(reg, actionSetCounterOpts, getActionSetCounterVecLabels())
	m := &metrics{
		actionSetResolutionCounterVec: *actionSetResolutionCounterVec,
		jobRuns: register(reg, prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kanister_job_runs_total",
			Help: "Total number of job pods that ended, by operation, result and reason",
		}, []string{"operation", "result", "reason"})),
		lastBackup: register(reg, prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "kanister_last_good_backup_timestamp_seconds",
			Help: "Time of the last good backup that a job pod made of the apps in a namespace",
		}, []string{"app_namespace"})),
		lastBackupTimes: map[string]time.Time{},
	}
	// Prometheus can only see an increase if the counter was there before.
	for _, op := range kandojob.Operations() {
		m.jobRuns.WithLabelValues(string(op), ActionSetCounterVecLabelResSuccess, "")
		for _, reason := range jobpod.Reasons() {
			m.jobRuns.WithLabelValues(string(op), ActionSetCounterVecLabelResFailure, string(reason))
		}
	}
	return m
}

// register returns the metric that is already registered, if there is one.
func register[C prometheus.Collector](reg prometheus.Registerer, c C) C {
	var already prometheus.AlreadyRegisteredError
	if err := reg.Register(c); errors.As(err, &already) {
		return already.ExistingCollector.(C)
	}
	return c
}
