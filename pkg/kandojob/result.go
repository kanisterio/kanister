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

package kandojob

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/kanisterio/errkit"
)

// resultPrefix marks the line with the result in kando's log. Only kando can
// write to that log, so the backup container can't forge a result.
const resultPrefix = "###Kanister-job-result###:"

// maxLogLine is the longest line of the log that can hold a result.
const maxLogLine = 1 << 20

// Reason says why a job failed.
type Reason string

const (
	// ReasonNoData means that the stream was empty.
	ReasonNoData Reason = "NoData"
	// ReasonStreamBroken means that the other container ended the stream
	// early.
	ReasonStreamBroken Reason = "StreamBroken"
	// ReasonUploadFailed means that the storage didn't take the backup.
	ReasonUploadFailed Reason = "UploadFailed"
	// ReasonDownloadFailed means that the backup couldn't be read.
	ReasonDownloadFailed Reason = "DownloadFailed"
	// ReasonDeleteFailed means that a snapshot couldn't be deleted.
	ReasonDeleteFailed Reason = "DeleteFailed"
	// ReasonRepositoryUnavailable means that the Kopia repository doesn't exist,
	// is damaged, or has another password.
	ReasonRepositoryUnavailable Reason = "RepositoryUnavailable"
	// ReasonFilesUnreadable means that kando can't read all files of a volume.
	ReasonFilesUnreadable Reason = "FilesUnreadable"
	// ReasonFilesNotRestored means that kando can't write a file, or can't give it
	// its owner.
	ReasonFilesNotRestored Reason = "FilesNotRestored"
	// ReasonInternal covers everything else, such as an invalid configuration.
	ReasonInternal Reason = "Internal"
)

// Result is the outcome of a job.
type Result struct {
	// Reason is empty if the job succeeded.
	Reason Reason `json:"reason,omitempty"`
	// Message has details for the log. It can name the bucket and the storage
	// error, so it isn't copied anywhere else.
	Message string `json:"message,omitempty"`
	// Path is where a backup was saved.
	Path string `json:"path,omitempty"`
	// Size is the number of bytes in the stream.
	Size int64 `json:"size,omitempty"`
	// Snapshot is the ID of a new Kopia snapshot.
	Snapshot string `json:"snapshot,omitempty"`
	// Files names the first files that couldn't be read or written.
	Files []string `json:"files,omitempty"`
}

// Succeeded returns whether the job did all it should.
func (r *Result) Succeeded() bool {
	return r != nil && r.Reason == ""
}

// Failure is an error with a Reason.
type Failure struct {
	Reason Reason
	Err    error
	// Files names the first files that the failure is about.
	Files []string
}

func (f *Failure) Error() string {
	return fmt.Sprintf("%s: %v", f.Reason, f.Err)
}

func (f *Failure) Unwrap() error {
	return f.Err
}

func reasonOf(err error) Reason {
	var f *Failure
	if errors.As(err, &f) {
		return f.Reason
	}
	return ReasonInternal
}

// WriteResult writes a result in the form that FindResult finds.
func WriteResult(w io.Writer, r *Result) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	// The line break before the prefix separates it from an unfinished line.
	_, err = fmt.Fprintf(w, "\n%s %s\n", resultPrefix, data)
	return err
}

// FindResult returns the last result in a log, or nil if there is none.
func FindResult(log io.Reader) (*Result, error) {
	var last string
	reader := bufio.NewReaderSize(log, maxLogLine)
	for {
		line, isPrefix, err := reader.ReadLine()
		if text, ok := strings.CutPrefix(string(line), resultPrefix); ok && !isPrefix {
			last = text
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, errkit.Wrap(err, "Failed to read kando's log")
		}
	}
	if last == "" {
		return nil, nil
	}
	result := &Result{}
	if err := json.Unmarshal([]byte(last), result); err != nil {
		return nil, errkit.Wrap(err, "Failed to decode the result in kando's log")
	}
	return result, nil
}
