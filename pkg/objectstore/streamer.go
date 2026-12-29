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

package objectstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/kanisterio/errkit"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

// ErrObjectNotFound is returned when an object doesn't exist in the store.
var ErrObjectNotFound = errors.New("object not found")

const (
	// firstPartSize is the size of the first parts of a multipart upload. Any
	// object that fits in one part is uploaded with a single request.
	firstPartSize = 8 << 20
	// maxPartSize is the largest part. All stores accept parts of this size.
	maxPartSize = 2048 << 20
	// partsPerSize is the number of parts that are uploaded before the part
	// size doubles. The size of a stream isn't known in advance, and stores
	// limit the number of parts of one object, so parts have to grow. With
	// these values the first 8 GiB are uploaded in 8 MiB parts, and a 5 TiB
	// object needs fewer than the 10,000 parts that S3 accepts.
	partsPerSize = 1000
	// maxPending limits how much data waits to be stored while the next part
	// is read. A part larger than this is stored on its own. An upload
	// therefore needs memory for maxPending or one part, whichever is larger,
	// and for the part that is being read.
	maxPending = 64 << 20
	// cleanupTimeout limits how long a failed upload tries to remove its parts.
	cleanupTimeout = 30 * time.Second
)

// SecretFunc returns the credentials to use now. Streamer calls it again while
// a long transfer is running, so that credentials can be replaced meanwhile.
type SecretFunc func(ctx context.Context) (*Secret, error)

// StaticSecret returns a SecretFunc for credentials that don't change.
func StaticSecret(secret *Secret) SecretFunc {
	return func(context.Context) (*Secret, error) {
		return secret, nil
	}
}

// Streamer copies single objects of unknown size to and from a bucket. Unlike
// Bucket, it never holds a whole object in memory, it stops when the context is
// canceled, and it doesn't leave an object behind when the source reader fails.
type Streamer interface {
	// Upload stores everything that r returns as the object called name, and
	// returns the number of bytes stored. If r returns an error other than
	// io.EOF, no object is created and the error is returned.
	Upload(ctx context.Context, name string, r io.Reader) (int64, error)
	// Open returns the content of an object. It returns ErrObjectNotFound if
	// there is no such object.
	Open(ctx context.Context, name string) (io.ReadCloser, error)
	// Remove deletes exactly one object, never others whose names start with
	// the same characters. Deleting an object that doesn't exist isn't an error.
	Remove(ctx context.Context, name string) error
	// Version returns a value that changes when an object is replaced. It is
	// empty if there is no such object.
	Version(ctx context.Context, name string) (string, error)
}

// NewStreamer returns a Streamer for a bucket.
func NewStreamer(ctx context.Context, config ProviderConfig, bucket string, secret SecretFunc) (Streamer, error) {
	s, err := secret(ctx)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, errkit.New("Invalid Secret value: nil")
	}
	switch config.Type {
	case ProviderTypeS3:
		return newS3Streamer(ctx, config, bucket, s, secret)
	case ProviderTypeGCS:
		return newGCSStreamer(ctx, bucket, s)
	case ProviderTypeAzure:
		return newAzureStreamer(bucket, s)
	default:
		return nil, errkit.New(fmt.Sprintf("unknown or unimplemented object store type %s", config.Type))
	}
}

// partWriter stores the parts of one object.
type partWriter interface {
	// putWhole stores an object that fits in one part.
	putWhole(ctx context.Context, data []byte) error
	// start is called before the first putPart.
	start(ctx context.Context) error
	// putPart stores one part. Parts are numbered from 1, and calls overlap.
	putPart(ctx context.Context, number int, data []byte) error
	// complete joins the parts, numbered from 1 to count, into the object.
	complete(ctx context.Context, count int) error
	// abort removes the parts. It is called with a context that is still
	// usable after the upload was canceled.
	abort(ctx context.Context) error
}

// partSize returns the size of a part, given its number.
func partSize(number int) int {
	size := firstPartSize
	for n := number - 1; n >= partsPerSize && size < maxPartSize; n -= partsPerSize {
		size *= 2
	}
	return size
}

// uploadParts splits r into parts and stores them with w.
func uploadParts(ctx context.Context, r io.Reader, w partWriter, sizeOf func(number int) int) (int64, error) {
	first, last, err := readPart(r, sizeOf(1))
	if err != nil {
		return 0, err
	}
	if last {
		if err := w.putWhole(ctx, first); err != nil {
			return 0, err
		}
		return int64(len(first)), nil
	}
	if err := w.start(ctx); err != nil {
		return 0, err
	}
	total, count, err := uploadAllParts(ctx, r, first, w, sizeOf)
	if err == nil {
		err = w.complete(ctx, count)
	}
	if err != nil {
		cleanupCtx, cancel := cleanupContext(ctx)
		defer cancel()
		if abortErr := w.abort(cleanupCtx); abortErr != nil {
			return 0, errkit.Append(err, errkit.Wrap(abortErr, "Failed to remove the unfinished upload"))
		}
		return 0, err
	}
	return total, nil
}

// uploadAllParts stores first and then the rest of r as parts. It returns the
// number of bytes and the number of parts.
func uploadAllParts(ctx context.Context, r io.Reader, first []byte, w partWriter, sizeOf func(number int) int) (int64, int, error) {
	group, groupCtx := errgroup.WithContext(ctx)
	pending := semaphore.NewWeighted(maxPending)
	var (
		total   int64
		count   int
		readErr error
	)
	for data, last := first, false; len(data) > 0; {
		count++
		total += int64(len(data))
		number, part, weight := count, data, min(int64(len(data)), maxPending)
		if err := pending.Acquire(groupCtx, weight); err != nil {
			break // The cause is returned below.
		}
		group.Go(func() error {
			defer pending.Release(weight)
			return w.putPart(groupCtx, number, part)
		})
		// A failed part cancels groupCtx, and then reading on is pointless.
		if last || groupCtx.Err() != nil {
			break
		}
		if data, last, readErr = readPart(r, sizeOf(count+1)); readErr != nil {
			break
		}
	}
	if err := group.Wait(); err != nil {
		return 0, 0, err
	}
	if readErr != nil {
		return 0, 0, readErr
	}
	return total, count, ctx.Err()
}

// readPart reads up to size bytes. last is true if r has no more data.
// io.ReadFull doesn't fit here, because it returns io.ErrUnexpectedEOF both for
// a reader that ends early and for one that reports that it was cut off.
func readPart(r io.Reader, size int) (data []byte, last bool, err error) {
	data = make([]byte, size)
	filled := 0
	for filled < size {
		n, err := r.Read(data[filled:])
		filled += n
		if errors.Is(err, io.EOF) {
			return data[:filled], true, nil
		}
		if err != nil {
			return nil, false, err
		}
	}
	return data, false, nil
}

// cleanupContext returns a context for removing what a failed or canceled
// transfer left behind.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}
