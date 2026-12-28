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

// Package fakes3 is an S3 server for tests. It keeps objects in memory and
// implements only the requests that Kanister and Kopia make.
package fakes3

import (
	"bufio"
	"bytes"
	"crypto/md5" //nolint:gosec // S3 defines ETags as MD5 sums.
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// AccessKeyID and SecretAccessKey are what tests use to sign in.
const (
	AccessKeyID     = "test-access-key"
	SecretAccessKey = "test-secret-key"
)

type object struct {
	data     []byte
	etag     string
	modified time.Time
}

type upload struct {
	bucket, key string
	parts       map[int][]byte
}

// Server is a running S3 server.
type Server struct {
	*httptest.Server

	mu      sync.Mutex
	buckets map[string]map[string]object
	uploads map[string]*upload
	nextID  int
	aborted int

	// Intercept, if set, sees each request first. It returns true if it has
	// answered the request itself.
	Intercept func(w http.ResponseWriter, r *http.Request) bool
}

// New starts a server with empty buckets.
func New(buckets ...string) *Server {
	s := &Server{
		buckets: map[string]map[string]object{},
		uploads: map[string]*upload{},
	}
	for _, b := range buckets {
		s.buckets[b] = map[string]object{}
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// Object returns the content of an object, and whether it exists.
func (s *Server) Object(bucket, key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.buckets[bucket][key]
	return o.data, ok
}

// Put stores an object.
func (s *Server) Put(bucket, key string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.put(bucket, key, data)
}

func (s *Server) put(bucket, key string, data []byte) string {
	sum := md5.Sum(data) //nolint:gosec // S3 defines ETags as MD5 sums.
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	s.buckets[bucket][key] = object{data: data, etag: etag, modified: time.Now().UTC()}
	return etag
}

// Keys returns the sorted names of the objects in a bucket.
func (s *Server) Keys(bucket string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.buckets[bucket]))
	for k := range s.buckets[bucket] {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// OpenUploads returns the number of unfinished multipart uploads.
func (s *Server) OpenUploads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.uploads)
}

// AbortedUploads returns how many multipart uploads were aborted.
func (s *Server) AbortedUploads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.aborted
}

// Fail answers a request with an S3 error.
func Fail(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if s.Intercept != nil && s.Intercept(w, r) {
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	body, err := readBody(r)
	if err != nil {
		Fail(w, http.StatusBadRequest, "IncompleteBody")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	objects, ok := s.buckets[bucket]
	if !ok {
		Fail(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	if key == "" {
		s.serveBucket(w, r, bucket, objects)
		return
	}
	q := r.URL.Query()
	switch {
	case q.Has("uploads") || q.Has("uploadId"):
		s.serveUpload(w, r, bucket, key, body)
	case r.Method == http.MethodPut && r.Header.Get("If-None-Match") == "*" && objects[key].etag != "":
		Fail(w, http.StatusPreconditionFailed, "PreconditionFailed")
	case r.Method == http.MethodPut:
		w.Header().Set("ETag", s.put(bucket, key, body))
	case r.Method == http.MethodDelete:
		delete(objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		serveObject(w, r, key, objects)
	}
}

// readBody also decodes the chunks that some clients sign one by one:
// "<size>;chunk-signature=<signature>\r\n<data>\r\n".
func readBody(r *http.Request) ([]byte, error) {
	if !strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		return io.ReadAll(r.Body)
	}
	in := bufio.NewReader(r.Body)
	var body []byte
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return nil, err
		}
		size, _, _ := strings.Cut(strings.TrimSpace(line), ";")
		n, err := strconv.ParseInt(size, 16, 32)
		if err != nil || n == 0 {
			return body, err
		}
		chunk := make([]byte, n+2)
		if _, err := io.ReadFull(in, chunk); err != nil {
			return nil, err
		}
		body = append(body, chunk[:n]...)
	}
}

func serveObject(w http.ResponseWriter, r *http.Request, key string, objects map[string]object) {
	o, ok := objects[key]
	if !ok {
		Fail(w, http.StatusNotFound, "NoSuchKey")
		return
	}
	w.Header().Set("ETag", o.etag)
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", o.modified, bytes.NewReader(o.data))
}

func (s *Server) serveUpload(w http.ResponseWriter, r *http.Request, bucket, key string, body []byte) {
	q := r.URL.Query()
	id := q.Get("uploadId")
	if id == "" {
		s.nextID++
		id = strconv.Itoa(s.nextID)
		s.uploads[id] = &upload{bucket: bucket, key: key, parts: map[int][]byte{}}
		writeXML(w, struct {
			XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
			UploadID string   `xml:"UploadId"`
		}{UploadID: id})
		return
	}
	u, ok := s.uploads[id]
	if !ok || u.bucket != bucket || u.key != key {
		Fail(w, http.StatusNotFound, "NoSuchUpload")
		return
	}
	switch r.Method {
	case http.MethodPut:
		number, _ := strconv.Atoi(q.Get("partNumber"))
		u.parts[number] = body
		w.Header().Set("ETag", fmt.Sprintf(`"part-%d"`, number))
	case http.MethodDelete:
		delete(s.uploads, id)
		s.aborted++
		w.WriteHeader(http.StatusNoContent)
	default:
		s.completeUpload(w, id, u, body)
	}
}

func (s *Server) completeUpload(w http.ResponseWriter, id string, u *upload, body []byte) {
	var req struct {
		Parts []struct {
			PartNumber int
			ETag       string
		} `xml:"Part"`
	}
	if err := xml.Unmarshal(body, &req); err != nil {
		Fail(w, http.StatusBadRequest, "MalformedXML")
		return
	}
	var data []byte
	for i, p := range req.Parts {
		part, ok := u.parts[p.PartNumber]
		if !ok || (i > 0 && req.Parts[i-1].PartNumber >= p.PartNumber) {
			Fail(w, http.StatusBadRequest, "InvalidPart")
			return
		}
		data = append(data, part...)
	}
	delete(s.uploads, id)
	writeXML(w, struct {
		XMLName xml.Name `xml:"CompleteMultipartUploadResult"`
		ETag    string
	}{ETag: s.put(u.bucket, u.key, data)})
}

type listedObject struct {
	Key          string
	Size         int
	ETag         string
	LastModified string
	StorageClass string
}

func (s *Server) serveBucket(w http.ResponseWriter, r *http.Request, bucket string, objects map[string]object) {
	q := r.URL.Query()
	if r.Method == http.MethodHead {
		w.Header().Set("X-Amz-Bucket-Region", "us-east-1")
		return
	}
	if q.Has("location") {
		writeXML(w, struct {
			XMLName xml.Name `xml:"LocationConstraint"`
		}{})
		return
	}
	res := struct {
		XMLName     xml.Name `xml:"ListBucketResult"`
		Name        string
		Prefix      string
		KeyCount    int
		MaxKeys     int
		IsTruncated bool
		Contents    []listedObject
	}{Name: bucket, Prefix: q.Get("prefix"), MaxKeys: 1000}
	for key, o := range objects {
		if strings.HasPrefix(key, res.Prefix) {
			res.Contents = append(res.Contents, listedObject{
				Key: key, Size: len(o.data), ETag: o.etag, LastModified: o.modified.Format(time.RFC3339Nano), StorageClass: "STANDARD",
			})
		}
	}
	sort.Slice(res.Contents, func(i, j int) bool { return res.Contents[i].Key < res.Contents[j].Key })
	res.KeyCount = len(res.Contents)
	writeXML(w, res)
}

func writeXML(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/xml")
	_ = xml.NewEncoder(w).Encode(v)
}
