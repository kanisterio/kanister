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

// Package datasocket is the local HTTP service between a backup container and
// the kando container in the same pod. HTTP is used, instead of raw bytes, so
// that both sides can tell a finished stream from one that was cut off.
//
// The package only uses the standard library, because the small kando-pipe
// program shares it.
package datasocket

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"time"
)

const (
	// EnvSocket is the environment variable with the path of the socket.
	EnvSocket = "KANISTER_DATA_SOCKET"
	// DataPath takes a backup with PUT, and returns one with GET.
	DataPath = "/v1/data"
	// HealthPath answers as soon as the service is running.
	HealthPath = "/v1/healthz"

	// baseURL has a host only because HTTP needs one.
	baseURL = "http://kando"

	socketMode = 0o660

	// The replies don't say more than this, because the backup container isn't
	// trusted with details of the storage.
	uploadFailed   = "Upload failed"
	downloadFailed = "Download failed"
	alreadyUsed    = "This run has already used its data stream"
	wrongDirection = "This run doesn't transfer data in that direction"
)

// ErrDisconnected means that the other side ended the stream early.
var ErrDisconnected = errors.New("the other side closed the connection")

var errRefused = errors.New("the data stream was refused")

// Service handles the one data stream of a run. Exactly one of Save and Open
// must be set.
type Service struct {
	// Socket is the path to listen on.
	Socket string
	// Marker is a file that records that a stream has started. It makes a
	// restarted service refuse a second stream, so it has to be on a volume
	// that outlives the container.
	Marker string
	// Save stores a backup. If reading fails, the backup is incomplete and
	// Save must return an error.
	Save func(ctx context.Context, r io.Reader) error
	// Open returns the backup to restore.
	Open func(ctx context.Context) (io.ReadCloser, error)
	// Sent is called at the end of a restore, with the number of bytes. The
	// error is nil only if the whole backup was sent. It is ErrDisconnected if
	// the other side stopped reading, rather than Open's reader failing.
	Sent func(size int64, err error)
	// ShutdownGrace is how long a running stream may continue after the
	// context of Run is canceled.
	ShutdownGrace time.Duration
}

// Run listens on the socket until ctx is canceled.
func (s *Service) Run(ctx context.Context) error {
	// A socket is left behind if the container was restarted.
	if err := os.Remove(s.Socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed to remove the old socket: %w", err)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", s.Socket)
	if err != nil {
		return fmt.Errorf("failed to listen on the socket: %w", err)
	}
	// The containers run as different users, but share the group that owns the
	// volume.
	if err := os.Chmod(s.Socket, socketMode); err != nil {
		return errors.Join(err, listener.Close())
	}

	streamCtx, stopStreams := context.WithCancel(context.WithoutCancel(ctx))
	defer stopStreams()
	server := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: time.Minute,
		BaseContext:       func(net.Listener) context.Context { return streamCtx },
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	graceCtx, cancel := context.WithTimeout(streamCtx, s.ShutdownGrace)
	defer cancel()
	if err := server.Shutdown(graceCtx); err != nil {
		// Tell the stream to stop, and give it time to clean up.
		stopStreams()
		_ = server.Close()
		lastCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.ShutdownGrace)
		defer cancel()
		return server.Shutdown(lastCtx)
	}
	return nil
}

// Handler returns the HTTP interface of the service.
func (s *Service) Handler() http.Handler {
	var used atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+HealthPath, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	stream := func(enabled bool, serve http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !enabled {
				refuse(w, wrongDirection, http.StatusMethodNotAllowed)
				return
			}
			if !used.CompareAndSwap(false, true) || !s.mark() {
				refuse(w, alreadyUsed, http.StatusConflict)
				return
			}
			serve(w, r)
		}
	}
	mux.HandleFunc("PUT "+DataPath, stream(s.Save != nil, s.serveUpload))
	mux.HandleFunc("GET "+DataPath, stream(s.Open != nil, s.serveDownload))
	return mux
}

// refuse replies with an error at once. By default, the server would first wait
// for more of the request, and a command can take long to produce that.
func refuse(w http.ResponseWriter, message string, status int) {
	_ = http.NewResponseController(w).EnableFullDuplex()
	w.Header().Set("Connection", "close")
	http.Error(w, message, status)
}

// mark records that a stream has started. It returns false if one had started
// before, or if that can't be recorded.
func (s *Service) mark() bool {
	f, err := os.OpenFile(s.Marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	return f.Close() == nil
}

func (s *Service) serveUpload(w http.ResponseWriter, r *http.Request) {
	if err := s.Save(r.Context(), r.Body); err != nil {
		refuse(w, uploadFailed, http.StatusBadGateway)
		return
	}
	_, _ = io.WriteString(w, "saved\n")
}

func (s *Service) serveDownload(w http.ResponseWriter, r *http.Request) {
	src, err := s.Open(r.Context())
	if err != nil {
		refuse(w, downloadFailed, http.StatusBadGateway)
		return
	}
	defer src.Close() //nolint:errcheck
	w.Header().Set("Content-Type", "application/octet-stream")
	// Sending the headers now makes even an empty backup a chunked reply, so
	// that an error can always be told apart from the end.
	_ = http.NewResponseController(w).Flush()
	size, err := io.Copy(w, src)
	if err != nil && r.Context().Err() != nil {
		// Reading may have failed too, but only because of this.
		err = fmt.Errorf("%w: %v", ErrDisconnected, err)
	}
	s.Sent(size, err)
	if err != nil {
		// Break the connection. Returning normally would look like the end of
		// the backup.
		panic(http.ErrAbortHandler)
	}
}

// Client calls a Service.
type Client struct {
	socket string
}

// NewClient returns a client for the service on a socket.
func NewClient(socket string) *Client {
	return &Client{socket: socket}
}

// Upload sends r as the backup. It returns nil only after the backup was saved.
// If r returns an error other than io.EOF, the service is told that the backup
// is incomplete. Closing r must make a call to Read return, because Upload does
// that if the service fails while r has nothing to send.
func (c *Client) Upload(ctx context.Context, r io.ReadCloser) error {
	resp, err := c.do(ctx, http.MethodPut, DataPath, r)
	if err != nil {
		return err
	}
	return resp.Close()
}

// Download returns the backup. Its reader returns io.EOF only at the real end.
func (c *Client) Download(ctx context.Context) (io.ReadCloser, error) {
	return c.do(ctx, http.MethodGet, DataPath, nil)
}

// Health returns nil if the service is running.
func (c *Client) Health(ctx context.Context) error {
	resp, err := c.do(ctx, http.MethodGet, HealthPath, nil)
	if err != nil {
		return err
	}
	return resp.Close()
}

func (c *Client) do(ctx context.Context, method, path string, body io.ReadCloser) (io.ReadCloser, error) {
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, "unix", c.socket)
			if err != nil || body == nil {
				return conn, err
			}
			return &watchedConn{Conn: conn, closed: body}, nil
		},
		DisableKeepAlives:  true,
		DisableCompression: true,
	}}
	var reqBody io.Reader
	if body != nil {
		reqBody = body
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, reqBody)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close() //nolint:errcheck
		reason, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("%w: %s: %s", errRefused, resp.Status, reason)
	}
	return resp.Body, nil
}

// watchedConn closes something when the other side closes the connection. The
// HTTP client reads the connection all the time, but doesn't return before the
// request body does.
type watchedConn struct {
	net.Conn
	closed io.Closer
}

func (c *watchedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		_ = c.closed.Close()
	}
	return n, err
}
