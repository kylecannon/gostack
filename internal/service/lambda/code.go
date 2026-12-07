package lambda

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/inproc"
)

// The package limits LocalStack applies by default: LAMBDA_LIMITS_CODE_SIZE_ZIPPED
// and LAMBDA_LIMITS_CODE_SIZE_UNZIPPED.
const (
	zippedLimit   = 52_428_800
	unzippedLimit = 262_144_000
)

// s3ErrorLimit is how much of a failed GetObject's body is read for its error.
const s3ErrorLimit = 64 << 10

// defaultHost is LOCALSTACK_HOST's default, for a Provider given no host.
const defaultHost = "localhost.localstack.cloud:4566"

// codePath is where a package is downloaded, under the service's developer
// prefix: /_gostack/services/lambda/code/<id>.
const codePath = "/_gostack/services/lambda/code/"

// errNotZip is why a package is refused: it does not unzip.
var errNotZip = errors.New("not a zip archive")

// notZip is LocalStack's answer to a package that does not unzip.
func notZip() error {
	return invalidParameter("Could not unzip uploaded file. Please check your file, then try to upload again.")
}

// unzippedTooLarge is LocalStack's answer to a package that unzips to its
// limit or more.
func unzippedTooLarge() error {
	return invalidParameter("Unzipped size must be smaller than " + strconv.Itoa(unzippedLimit) + " bytes")
}

// unzippedSize is the sum of the sizes of the files in the zip archive r of
// size bytes, as Python's zipfile reports them.
func unzippedSize(r io.ReaderAt, size int64) (uint64, error) {
	z, err := zip.NewReader(r, size)
	if err != nil {
		return 0, errNotZip
	}

	var total uint64
	for _, f := range z.File {
		total += f.UncompressedSize64
	}

	return total, nil
}

// checkZip refuses an archive that does not unzip or unzips too large.
func checkZip(r io.ReaderAt, size int64) error {
	total, err := unzippedSize(r, size)

	switch {
	case err != nil:
		return notZip()
	case total >= unzippedLimit:
		return unzippedTooLarge()
	default:
		return nil
	}
}

// codeSum is a package's CodeSha256: its SHA-256 in base64.
func codeSum(h hash.Hash) string {
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// storeZip checks a package sent in the request and stores it.
func (p *Provider) storeZip(data []byte) (*codeRef, error) {
	err := checkZip(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}

	h := sha256.New()
	h.Write(data)

	return p.storeBlob(bytes.NewReader(data), h)
}

// storeBlob writes r to a new blob. sum is the SHA-256 of what r holds, or
// of what it has left of it once read.
func (p *Provider) storeBlob(r io.Reader, sum hash.Hash) (*codeRef, error) {
	w, err := p.blobs.Create()
	if err != nil {
		return nil, serviceError("store the package: " + err.Error())
	}

	_, err = io.Copy(w, r)
	if err != nil {
		w.Abort()

		return nil, fmt.Errorf("copy the package: %w", err)
	}

	id, size, err := w.Commit()
	if err != nil {
		return nil, serviceError("store the package: " + err.Error())
	}

	return &codeRef{ID: randomID(), Blob: id, Sha256: codeSum(sum), Size: size}, nil
}

// storeS3 fetches a package from S3 with GetObject, as the caller, stores it
// and checks it.
func (p *Provider) storeS3(ctx context.Context, c *call, bucket, key string, objectVersion *string) (*codeRef, error) {
	query := url.Values{}
	if objectVersion != nil && *objectVersion != "" {
		query.Set("versionId", *objectVersion)
	}

	resp, err := p.client.Stream(ctx, inproc.Call{
		Account: c.account, Region: c.region, Service: "s3", Method: http.MethodGet,
		Path: "/" + bucket + "/" + key, Query: query,
	}, nil, 0)
	if err != nil {
		return nil, serviceError("S3 GetObject: " + err.Error())
	}

	defer func() { _ = resp.Body.Close() }()

	if !resp.OK() {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, s3ErrorLimit))

		return nil, s3Failure(resp.Status, body)
	}

	h := sha256.New()

	code, err := p.storeBlob(io.TeeReader(resp.Body, h), h)
	if err != nil {
		if _, ok := errors.AsType[*awserr.Error](err); ok {
			return nil, err
		}

		return nil, serviceError("S3 GetObject: " + err.Error())
	}

	err = p.checkBlob(code)
	if err != nil {
		_ = p.blobs.Remove(code.Blob)

		return nil, err
	}

	return code, nil
}

// checkBlob checks a stored package as checkZip does.
func (p *Provider) checkBlob(code *codeRef) error {
	r, err := p.blobs.Open(code.Blob)
	if err != nil {
		return serviceError("read the package: " + err.Error())
	}

	defer func() { _ = r.Close() }()

	return checkZip(&seekReaderAt{r: r}, code.Size)
}

// s3Failure is LocalStack's answer to a GetObject that failed: the S3 error's
// code and message.
func s3Failure(status int, body []byte) error {
	var e struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}

	if xml.Unmarshal(body, &e) != nil || e.Code == "" {
		if status == http.StatusNotImplemented {
			return serviceError("S3 is not enabled")
		}

		e.Code = strconv.Itoa(status)
		e.Message = http.StatusText(status)
	}

	return invalidParameter("Error occurred while GetObject. S3 Error Code: " + e.Code +
		". S3 Error Message: " + e.Message)
}

// seekReaderAt reads at an offset through Seek and Read, one read at a time.
type seekReaderAt struct {
	mu sync.Mutex
	r  io.ReadSeeker
}

func (s *seekReaderAt) ReadAt(b []byte, off int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.r.Seek(off, io.SeekStart)
	if err != nil {
		return 0, err
	}

	n, err := io.ReadFull(s.r, b)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}

	return n, err
}

// imageCode is the record of an image package. Without a registry to ask,
// the digest is the SHA-256 of the URI: stable, and in AWS's form.
func imageCode(uri string) *imageRef {
	sum := sha256.Sum256([]byte(uri))

	return &imageRef{URI: uri, Sha256: hex.EncodeToString(sum[:])}
}

// resolvedImageURI is the image's URI by digest, as LocalStack writes it.
func (i *imageRef) resolvedImageURI() string {
	repo := i.URI
	if at := strings.LastIndex(repo, ":"); at >= 0 {
		repo = repo[:at]
	} else {
		repo = ""
	}

	return repo + "@sha256:" + i.Sha256
}

// location is the URL a package is downloaded from, without credentials.
func (p *Provider) location(code *codeRef) string {
	host := p.settings().Host
	if host == "" {
		host = defaultHost
	}

	return "http://" + host + codePath + code.ID
}

// removeUnused removes the blob of a package no version of fn names any
// more. The caller holds the State's lock.
func (p *Provider) removeUnused(fn *function, code *codeRef) {
	if code != nil && !fn.codeUsed(code) {
		_ = p.blobs.Remove(code.Blob)
	}
}

// dropCode removes the blobs of every package of fn, which is gone.
func (p *Provider) dropCode(fn *function) {
	seen := map[string]bool{}

	for _, v := range fn.Versions {
		if v.Code != nil && !seen[v.Code.ID] {
			seen[v.Code.ID] = true
			_ = p.blobs.Remove(v.Code.Blob)
		}
	}
}

// mountDeveloper adds the route Code.Location points at.
func (p *Provider) mountDeveloper(r chi.Router) {
	r.Get("/code/{id}", p.serveCode)
}

// serveCode answers a download of a package by its Code.Location id. It needs
// no credentials, as a presigned URL does not.
func (p *Provider) serveCode(w http.ResponseWriter, r *http.Request) {
	code := p.findCode(chi.URLParam(r, "id"))
	if code == nil {
		http.NotFound(w, r)

		return
	}

	body, err := p.blobs.Open(code.Blob)
	if err != nil {
		http.NotFound(w, r)

		return
	}

	defer func() { _ = body.Close() }()

	w.Header().Set("Content-Type", "application/zip")
	http.ServeContent(w, r, "", time.Time{}, body)
}

// codeWithID is the package with the Code.Location id that a function
// version, a layer version or a function version's layer names in s, nil
// when none does. The caller holds the lock.
func (s *State) codeWithID(id string) *codeRef {
	for _, fn := range s.functions {
		for _, v := range fn.Versions {
			if v.Code != nil && v.Code.ID == id {
				return v.Code
			}

			for _, ref := range v.Layers {
				if ref.Code.ID == id {
					return ref.Code
				}
			}
		}
	}

	for _, l := range s.layers {
		for _, lv := range l.Versions {
			if lv.Code.ID == id {
				return lv.Code
			}
		}
	}

	return nil
}

// findCode is the package with the Code.Location id, nil when no version
// names one.
func (p *Provider) findCode(id string) *codeRef {
	if id == "" {
		return nil
	}

	var found *codeRef

	p.states.Range(func(_, _ string, s *State) bool {
		s.mu.RLock()
		defer s.mu.RUnlock()

		found = s.codeWithID(id)

		return found == nil
	})

	return found
}
