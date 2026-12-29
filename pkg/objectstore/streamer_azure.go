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
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/streaming"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/go-autorest/autorest/azure"
	"github.com/kanisterio/errkit"
)

type azureStreamer struct {
	client *container.Client
	bucket string
	sizeOf func(number int) int
}

// AzureBlobEndpoint returns the URL of the blob service of a storage account.
func AzureBlobEndpoint(s *SecretAzure) (string, error) {
	domain, err := AzureStorageDomain(s)
	if err != nil {
		return "", err
	}
	return "https://" + s.StorageAccount + "." + domain, nil
}

// AzureStorageDomain returns the domain of the blob service in the cloud that a
// storage account belongs to.
func AzureStorageDomain(s *SecretAzure) (string, error) {
	env := azure.PublicCloud
	if s.EnvironmentName != "" {
		var err error
		if env, err = azure.EnvironmentFromName(s.EnvironmentName); err != nil {
			return "", errkit.Wrap(err, "Unknown Azure environment", "environment", s.EnvironmentName)
		}
	}
	return "blob." + env.StorageEndpointSuffix, nil
}

func newAzureStreamer(bucket string, secret *Secret) (Streamer, error) {
	if secret.Type != SecretTypeAzStorageAccount || secret.Azure == nil {
		return nil, errkit.New(fmt.Sprintf("invalid secret type %s", secret.Type))
	}
	endpoint, err := AzureBlobEndpoint(secret.Azure)
	if err != nil {
		return nil, err
	}
	return newAzureStreamerForEndpoint(endpoint, bucket, secret.Azure, nil)
}

func newAzureStreamerForEndpoint(endpoint, bucket string, s *SecretAzure, opts *container.ClientOptions) (Streamer, error) {
	containerURL := endpoint + "/" + url.PathEscape(bucket)
	var client *container.Client
	if s.SASToken != "" {
		var err error
		client, err = container.NewClientWithNoCredential(containerURL+"?"+strings.TrimPrefix(s.SASToken, "?"), opts)
		if err != nil {
			return nil, errkit.Wrap(err, "Failed to create the Azure client")
		}
	} else {
		cred, err := container.NewSharedKeyCredential(s.StorageAccount, s.StorageKey)
		if err != nil {
			return nil, errkit.Wrap(err, "Invalid Azure storage key")
		}
		client, err = container.NewClientWithSharedKeyCredential(containerURL, cred, opts)
		if err != nil {
			return nil, errkit.Wrap(err, "Failed to create the Azure client")
		}
	}
	return &azureStreamer{client: client, bucket: bucket, sizeOf: partSize}, nil
}

func (s *azureStreamer) Upload(ctx context.Context, name string, r io.Reader) (int64, error) {
	w := &azurePartWriter{client: s.client.NewBlockBlobClient(cloudName(name))}
	n, err := uploadParts(ctx, r, w, s.sizeOf)
	return n, errkit.Wrap(err, "Failed to upload the object", "bucket", s.bucket, "name", name)
}

func (s *azureStreamer) Open(ctx context.Context, name string) (io.ReadCloser, error) {
	out, err := s.client.NewBlobClient(cloudName(name)).DownloadStream(ctx, nil)
	if err != nil {
		if bloberror.HasCode(err, bloberror.BlobNotFound) {
			err = ErrObjectNotFound
		}
		return nil, errkit.Wrap(err, "Failed to open the object", "bucket", s.bucket, "name", name)
	}
	return out.NewRetryReader(ctx, &blob.RetryReaderOptions{MaxRetries: maxDownloadRetries}), nil
}

func (s *azureStreamer) Remove(ctx context.Context, name string) error {
	_, err := s.client.NewBlobClient(cloudName(name)).Delete(ctx, nil)
	if bloberror.HasCode(err, bloberror.BlobNotFound) {
		return nil
	}
	return errkit.Wrap(err, "Failed to delete the object", "bucket", s.bucket, "name", name)
}

func (s *azureStreamer) Version(ctx context.Context, name string) (string, error) {
	out, err := s.client.NewBlobClient(cloudName(name)).GetProperties(ctx, nil)
	if bloberror.HasCode(err, bloberror.BlobNotFound) {
		return "", nil
	}
	if err == nil && out.ETag == nil {
		err = errkit.New("the reply has no ETag")
	}
	if err != nil {
		return "", errkit.Wrap(err, "Failed to look up the object", "bucket", s.bucket, "name", name)
	}
	return string(*out.ETag), nil
}

type azurePartWriter struct {
	client *blockblob.Client
}

func (w *azurePartWriter) putWhole(ctx context.Context, data []byte) error {
	_, err := w.client.Upload(ctx, streaming.NopCloser(bytes.NewReader(data)), nil)
	return err
}

func (w *azurePartWriter) start(context.Context) error {
	return nil
}

func (w *azurePartWriter) putPart(ctx context.Context, number int, data []byte) error {
	_, err := w.client.StageBlock(ctx, azureBlockID(number), streaming.NopCloser(bytes.NewReader(data)), nil)
	return err
}

func (w *azurePartWriter) complete(ctx context.Context, count int) error {
	ids := make([]string, count)
	for i := range ids {
		ids[i] = azureBlockID(i + 1)
	}
	_, err := w.client.CommitBlockList(ctx, ids, nil)
	return err
}

// abort does nothing, because Azure deletes blocks that aren't part of an object
// by itself after a week, and has no request to do it sooner.
func (w *azurePartWriter) abort(context.Context) error {
	return nil
}

func azureBlockID(number int) string {
	return base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "%08d", number))
}
