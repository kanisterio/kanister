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

package datasocket

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"gopkg.in/check.v1"
)

func Test(t *testing.T) { check.TestingT(t) }

type DataSocketSuite struct{}

var _ = check.Suite(&DataSocketSuite{})

var errBroken = errors.New("broken")

func body(data string) io.ReadCloser { return io.NopCloser(strings.NewReader(data)) }

// start runs a service and returns a client for it. stop ends the service and
// returns its error.
func start(c *check.C, s *Service) (client *Client, stop func() error) {
	if s.Socket == "" {
		dir := c.MkDir()
		s.Socket = filepath.Join(dir, "data.sock")
		s.Marker = filepath.Join(dir, "started")
	}
	if s.ShutdownGrace == 0 {
		s.ShutdownGrace = 5 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	client = NewClient(s.Socket)
	for i := 0; client.Health(ctx) != nil; i++ {
		c.Assert(i < 500, check.Equals, true, check.Commentf("the service didn't start"))
		time.Sleep(10 * time.Millisecond)
	}
	return client, func() error {
		cancel()
		return <-done
	}
}

func (s *DataSocketSuite) TestUpload(c *check.C) {
	var saved bytes.Buffer
	client, stop := start(c, &Service{Save: func(_ context.Context, r io.Reader) error {
		_, err := io.Copy(&saved, r)
		return err
	}})
	want := strings.Repeat("backup data ", 100000)
	c.Assert(client.Upload(context.Background(), body(want)), check.IsNil)
	c.Assert(saved.String() == want, check.Equals, true)

	// Only one stream is accepted, in any direction.
	err := client.Upload(context.Background(), body("again"))
	c.Assert(err, check.ErrorMatches, ".*409.*already used.*\n")
	_, err = client.Download(context.Background())
	c.Assert(err, check.ErrorMatches, ".*405.*\n")
	c.Assert(saved.Len(), check.Equals, len(want))
	c.Assert(stop(), check.IsNil)
}

func (s *DataSocketSuite) TestRestartedServiceRefusesStreams(c *check.C) {
	calls := 0
	service := &Service{Save: func(_ context.Context, r io.Reader) error {
		calls++
		_, err := io.Copy(io.Discard, r)
		return err
	}}
	client, stop := start(c, service)
	c.Assert(client.Upload(context.Background(), body("data")), check.IsNil)
	c.Assert(stop(), check.IsNil)
	// Leave a socket file behind, as a killed container does.
	c.Assert(os.WriteFile(service.Socket, nil, 0o600), check.IsNil)
	client, stop = start(c, service)
	c.Assert(client.Upload(context.Background(), body("data")), check.ErrorMatches, ".*409.*\n")
	c.Assert(calls, check.Equals, 1)
	c.Assert(stop(), check.IsNil)
}

func (s *DataSocketSuite) TestUnfinishedUploadIsNoticed(c *check.C) {
	result := make(chan error, 1)
	client, stop := start(c, &Service{Save: func(_ context.Context, r io.Reader) error {
		_, err := io.Copy(io.Discard, r)
		result <- err
		return err
	}})
	err := client.Upload(context.Background(), io.NopCloser(io.MultiReader(strings.NewReader(strings.Repeat("part", 10000)), iotest.ErrReader(errBroken))))
	c.Assert(errors.Is(err, errBroken), check.Equals, true)
	c.Assert(<-result, check.NotNil)
	c.Assert(stop(), check.IsNil)
}

func (s *DataSocketSuite) TestFailedUploadHidesTheReason(c *check.C) {
	client, stop := start(c, &Service{Save: func(context.Context, io.Reader) error {
		return errors.New("bucket secret-bucket refused access")
	}})
	err := client.Upload(context.Background(), body("data"))
	c.Assert(err, check.ErrorMatches, ".*502.*Upload failed\n")
	c.Assert(stop(), check.IsNil)
}

func (s *DataSocketSuite) TestFailureReachesAnIdleClient(c *check.C) {
	client, stop := start(c, &Service{Save: func(_ context.Context, r io.Reader) error {
		_, _ = r.Read(make([]byte, 10))
		return errBroken
	}})
	r, w := io.Pipe()
	defer w.Close() //nolint:errcheck
	go func() { _, _ = w.Write([]byte("data")) }()
	// The client never sends any more, and still gets the reply.
	c.Assert(client.Upload(context.Background(), r), check.ErrorMatches, ".*502.*Upload failed\n")
	c.Assert(client.Upload(context.Background(), r), check.ErrorMatches, ".*409.*\n")
	c.Assert(stop(), check.IsNil)
}

func (s *DataSocketSuite) TestDownload(c *check.C) {
	for _, want := range []string{"", "x", strings.Repeat("backup data ", 100000)} {
		sent := make(chan error, 1)
		client, stop := start(c, &Service{
			Open: func(context.Context) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(want)), nil },
			Sent: func(_ int64, err error) { sent <- err },
		})
		r, err := client.Download(context.Background())
		c.Assert(err, check.IsNil)
		got, err := io.ReadAll(r)
		c.Assert(err, check.IsNil)
		c.Assert(string(got) == want, check.Equals, true)
		c.Assert(<-sent, check.IsNil)
		c.Assert(client.Upload(context.Background(), body("data")), check.ErrorMatches, ".*405.*\n")
		c.Assert(stop(), check.IsNil)
	}
}

func (s *DataSocketSuite) TestBrokenDownloadIsNoticed(c *check.C) {
	for _, part := range []string{"", "part", strings.Repeat("backup data ", 100000)} {
		sent := make(chan error, 1)
		client, stop := start(c, &Service{
			Open: func(context.Context) (io.ReadCloser, error) {
				return io.NopCloser(io.MultiReader(strings.NewReader(part), iotest.ErrReader(errBroken))), nil
			},
			Sent: func(_ int64, err error) { sent <- err },
		})
		r, err := client.Download(context.Background())
		if err == nil {
			_, err = io.ReadAll(r)
		}
		c.Assert(err, check.NotNil)
		c.Assert(<-sent, check.Equals, errBroken)
		c.Assert(stop(), check.IsNil)
	}
}

func (s *DataSocketSuite) TestDownloadThatCannotStart(c *check.C) {
	client, stop := start(c, &Service{Open: func(context.Context) (io.ReadCloser, error) { return nil, errBroken }})
	_, err := client.Download(context.Background())
	c.Assert(err, check.ErrorMatches, ".*502.*Download failed\n")
	c.Assert(stop(), check.IsNil)
}

func (s *DataSocketSuite) TestShutdownWaitsForAStream(c *check.C) {
	started := make(chan struct{})
	release := make(chan struct{})
	client, stop := start(c, &Service{Save: func(ctx context.Context, r io.Reader) error {
		close(started)
		<-release
		return ctx.Err()
	}})
	uploaded := make(chan error, 1)
	go func() { uploaded <- client.Upload(context.Background(), body("data")) }()
	<-started
	stopped := make(chan error, 1)
	go func() { stopped <- stop() }()
	time.Sleep(50 * time.Millisecond)
	close(release)
	c.Assert(<-uploaded, check.IsNil)
	c.Assert(<-stopped, check.IsNil)
}

func (s *DataSocketSuite) TestShutdownStopsAStreamAfterTheGracePeriod(c *check.C) {
	started := make(chan struct{})
	cleaned := make(chan struct{})
	client, stop := start(c, &Service{
		ShutdownGrace: 50 * time.Millisecond,
		Save: func(ctx context.Context, r io.Reader) error {
			close(started)
			<-ctx.Done()
			close(cleaned)
			return ctx.Err()
		},
	})
	uploaded := make(chan error, 1)
	r, w := io.Pipe()
	defer w.Close() //nolint:errcheck
	go func() { uploaded <- client.Upload(context.Background(), r) }()
	<-started
	_ = stop()
	<-cleaned
	c.Assert(<-uploaded, check.NotNil)
}

func (s *DataSocketSuite) TestRunFailsWithoutASocket(c *check.C) {
	dir := c.MkDir()
	c.Assert((&Service{Socket: filepath.Join(dir, "missing", "data.sock")}).Run(context.Background()), check.NotNil)
	c.Assert(os.MkdirAll(filepath.Join(dir, "full", "x"), 0o700), check.IsNil)
	c.Assert((&Service{Socket: filepath.Join(dir, "full")}).Run(context.Background()), check.ErrorMatches, "failed to remove.*")
	c.Assert(NewClient(filepath.Join(dir, "none")).Health(context.Background()), check.NotNil)
}

func (s *DataSocketSuite) TestUnwritableMarkerRefusesStreams(c *check.C) {
	dir := c.MkDir()
	client, stop := start(c, &Service{
		Socket: filepath.Join(dir, "data.sock"),
		Marker: filepath.Join(dir, "missing", "started"),
		Save:   func(context.Context, io.Reader) error { return nil },
	})
	c.Assert(client.Upload(context.Background(), body("data")), check.ErrorMatches, ".*409.*\n")
	c.Assert(stop(), check.IsNil)
}

func (s *DataSocketSuite) TestUnknownRequests(c *check.C) {
	service := &Service{Save: func(context.Context, io.Reader) error { return nil }}
	client, stop := start(c, service)
	_, err := client.do(context.Background(), http.MethodPost, DataPath, nil)
	c.Assert(err, check.ErrorMatches, "(?s).*405.*")
	_, err = client.do(context.Background(), http.MethodGet, "/v2/data", nil)
	c.Assert(err, check.ErrorMatches, "(?s).*404.*")
	_, err = client.do(context.Background(), "bad method", DataPath, nil)
	c.Assert(err, check.NotNil)
	info, err := os.Stat(service.Socket)
	c.Assert(err, check.IsNil)
	c.Assert(info.Mode().Perm(), check.Equals, os.FileMode(socketMode))
	c.Assert(stop(), check.IsNil)
}
