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

package kando

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/check.v1"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
	"github.com/kanisterio/kanister/pkg/datasocket"
	"github.com/kanisterio/kanister/pkg/kandojob"
	"github.com/kanisterio/kanister/pkg/objectstore"
	"github.com/kanisterio/kanister/pkg/testutil/fakes3"
)

type JobCommandSuite struct{}

var _ = check.Suite(&JobCommandSuite{})

func runKando(ctx context.Context, args ...string) (string, error) {
	out := &bytes.Buffer{}
	root := newRootCommand()
	root.SetOut(out)
	root.SetErr(io.Discard)
	root.SetArgs(args)
	err := root.ExecuteContext(ctx)
	return out.String(), err
}

func (s *JobCommandSuite) TestJob(c *check.C) {
	srv := fakes3.New("bucket")
	defer srv.Close()
	dir := c.MkDir()
	for name, v := range map[string]any{
		kandojob.ConfigFile: kandojob.Config{
			Operation: kandojob.OperationBackup,
			Path:      "dump",
			Location:  crv1alpha1.Location{Type: crv1alpha1.LocationTypeS3Compliant, Bucket: "bucket", Endpoint: srv.URL},
		},
		kandojob.CredentialsFile: kandojob.Credentials{Storage: &objectstore.Secret{
			Type: objectstore.SecretTypeAwsAccessKey,
			Aws:  &objectstore.SecretAws{AccessKeyID: fakes3.AccessKeyID, SecretAccessKey: fakes3.SecretAccessKey},
		}},
	} {
		data, err := json.Marshal(v)
		c.Assert(err, check.IsNil)
		c.Assert(os.WriteFile(filepath.Join(dir, name), data, 0o600), check.IsNil)
	}
	socket := filepath.Join(dir, "data.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type outcome struct {
		out string
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		out, err := runKando(ctx, "job", "run", "--socket", socket, "--config-dir", dir, "--credentials-dir", dir, "--state-dir", dir)
		done <- outcome{out, err}
	}()
	for i := 0; ; i++ {
		_, err := runKando(ctx, "job", "health", "--socket", socket)
		if err == nil {
			break
		}
		c.Assert(i < 500, check.Equals, true)
		time.Sleep(10 * time.Millisecond)
	}
	c.Assert(datasocket.NewClient(socket).Upload(ctx, io.NopCloser(strings.NewReader("data"))), check.IsNil)
	cancel()
	res := <-done
	c.Assert(res.err, check.IsNil)
	result, err := kandojob.FindResult(strings.NewReader(res.out))
	c.Assert(err, check.IsNil)
	c.Assert(result, check.DeepEquals, &kandojob.Result{Path: "dump", Size: 4})
	c.Assert(srv.Keys("bucket"), check.DeepEquals, []string{"dump"})
	_, err = os.Stat(filepath.Join(dir, jobMarkerFile))
	c.Assert(err, check.IsNil)
}

func (s *JobCommandSuite) TestJobWithoutConfig(c *check.C) {
	_, err := runKando(context.Background(), "job", "run", "--config-dir", c.MkDir(), "--credentials-dir", "x", "--state-dir", "x")
	c.Assert(err, check.ErrorMatches, "Failed to read a job file.*")
	_, err = runKando(context.Background(), "job", "run")
	c.Assert(err, check.ErrorMatches, "required flag.*")
}
