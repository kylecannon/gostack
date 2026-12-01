package s3

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"hash/crc64"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	s3api "github.com/kylecannon/gostack/internal/api/s3"
	"github.com/kylecannon/gostack/internal/protocol"
)

const (
	checksumComposite = "COMPOSITE"

	// minPartSize is the smallest part but the last (S3_UPLOAD_PART_MIN_SIZE).
	minPartSize   = 5 << 20
	maxPartNumber = 10000
	// uploadIDBytes gives the 128-character id of token_urlsafe(96).
	uploadIDBytes = 96
	// initiatorName is the DisplayName AWS still sends for the initiator of
	// an upload, as LocalStack hard-codes it.
	initiatorName = "webfile"
)

// MultipartUpload is an upload in progress. Its parts are blobs until it
// completes into one.
type MultipartUpload struct {
	ID        string
	Key       string
	Initiated protocol.SnapshotTime

	Metadata           map[string]string
	ContentType        string
	CacheControl       string
	ContentDisposition string
	ContentEncoding    string
	ContentLanguage    string
	Expires            string

	StorageClass string
	// The server-side encryption the object completes with, as Version holds it.
	ServerSideEncryption string
	SSEKMSKeyID          string
	BucketKeyEnabled     bool
	SSECustomerKeyMD5    string
	ChecksumAlgorithm    string
	ChecksumType         string

	// ACL and Tags are what the request's x-amz-acl, x-amz-grant-* and
	// x-amz-tagging headers give the object it completes into.
	ACL  *s3api.AccessControlPolicy
	Tags []s3api.Tag

	// Lock is the Object Lock the completed object gets, worked out when the
	// upload began.
	Lock Lock

	// KeyExisted records that the key held an object when the upload began,
	// which an If-None-Match completion treats as a conflict.
	KeyExisted bool

	// Parts maps a part number to its latest upload.
	Parts map[int32]*Part
}

// Part is one uploaded part of a multipart upload.
type Part struct {
	Number        int32
	BlobID        string
	Size          int64
	ETag          string
	LastModified  protocol.SnapshotTime
	ChecksumValue string
	// ChecksumAlgorithm is the algorithm of ChecksumValue, "" when the part
	// was sent without one.
	ChecksumAlgorithm string
	// BodyCRC64NVME is the CRC64NVME of the part's body when the part was sent
	// without a checksum, "" for a part stored before it was kept. A part whose
	// own algorithm is CRC64NVME keeps it in ChecksumValue. Completion combines
	// these into the object's checksum instead of hashing the body again. It is not
	// persisted: a restored part is hashed at completion, so the stored form
	// reads as it did.
	BodyCRC64NVME string `json:"-"`
}

// crc64nvme is the CRC64NVME of the part's body in its wire form, "" when it
// was not kept.
func (p *Part) crc64nvme() string {
	if p.ChecksumAlgorithm == algorithmCRC64NVME {
		return p.ChecksumValue
	}

	if p.ChecksumAlgorithm == "" {
		return p.BodyCRC64NVME
	}

	return ""
}

// ObjectPart is where one part of a completed multipart object lies in its
// body, as LocalStack's InternalObjectPart records it. GetObject and HeadObject
// with partNumber, and GetObjectAttributes, read it. Checksum is the part's
// checksum in a COMPOSITE object, "" otherwise.
type ObjectPart struct {
	Number   int32
	Offset   int64
	Size     int64
	ETag     string
	Checksum string
}

// partRange returns where the part uploaded as number lies in v's body, by the
// part's own number, not its position: an object completed from parts 1, 3 and
// 5 answers partNumber 3 with its second part and refuses 2, as LocalStack's
// get_part does and as GetObjectAttributes lists them. An object that was not
// uploaded in parts has one part, its whole body.
func (v *Version) partRange(number int32) (ObjectPart, bool) {
	if len(v.Parts) == 0 {
		return ObjectPart{Number: 1, Size: v.Size, ETag: v.ETag}, number == 1
	}

	i := slices.IndexFunc(v.Parts, func(part ObjectPart) bool { return part.Number == number })
	if i < 0 {
		return ObjectPart{}, false
	}

	return v.Parts[i], true
}

// CreateMultipartUpload starts an upload. The object's headers are taken now
// and applied when it completes.
func (p *Provider) CreateMultipartUpload(
	ctx context.Context, in *s3api.CreateMultipartUploadInput,
) (*s3api.CreateMultipartUploadOutput, error) {
	rc, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	b, err := p.bucket(rc.AccountID, deref(in.Bucket))
	if err != nil {
		return nil, err
	}

	err = p.checkClassAndKMSKey(ctx, in.StorageClass, in.SSEKMSKeyId, b)
	if err != nil {
		return nil, err
	}

	config, err := newObjectConfig(in.ACL, grantHeaders{
		fullControl: in.GrantFullControl, read: in.GrantRead, readACP: in.GrantReadACP, writeACP: in.GrantWriteACP,
	}, in.Tagging)
	if err != nil {
		return nil, err
	}

	algorithm, kind, err := uploadChecksumType(deref(in.ChecksumAlgorithm), deref(in.ChecksumType))
	if err != nil {
		return nil, err
	}

	enc, err := p.uploadEncryptionOf(ctx, in, b)
	if err != nil {
		return nil, err
	}

	upload := newUpload(in, algorithm, kind)

	upload.setEncryption(enc)
	upload.ACL, upload.Tags = config.acl, config.tags

	upload.Lock, err = b.lockFor(in.ObjectLockMode, in.ObjectLockRetainUntilDate, in.ObjectLockLegalHoldStatus)
	if err != nil {
		return nil, err
	}

	b.mu.Lock()

	if b.gone {
		b.mu.Unlock()

		return nil, noSuchBucket(b.Name)
	}

	upload.KeyExisted = hasCurrentObject(b, upload.Key)
	b.addUpload(upload)
	b.mu.Unlock()

	return createUploadOutput(in, upload, enc, uploadEncryptionRequest(in)), nil
}

// createUploadOutput is CreateMultipartUpload's answer for the upload it
// registered: its id, checksum settings and the encryption it echoes.
func createUploadOutput(
	in *s3api.CreateMultipartUploadInput, upload *MultipartUpload, enc objectEncryption, request encryptionRequest,
) *s3api.CreateMultipartUploadOutput {
	out := &s3api.CreateMultipartUploadOutput{
		Bucket:                  in.Bucket,
		Key:                     in.Key,
		UploadId:                &upload.ID,
		ChecksumAlgorithm:       nonEmpty(upload.ChecksumAlgorithm),
		ChecksumType:            nonEmpty(upload.ChecksumType),
		SSEKMSEncryptionContext: kmsContext(enc, in.SSEKMSEncryptionContext),
	}
	out.ServerSideEncryption, out.SSEKMSKeyId, out.BucketKeyEnabled = uploadEncryption(upload)
	out.SSECustomerAlgorithm, out.SSECustomerKeyMD5 = request.customer.echo()

	return out
}

// newUpload is the upload a CreateMultipartUpload starts, with the defaults
// PutObject gives an object.
func newUpload(in *s3api.CreateMultipartUploadInput, algorithm, kind string) *MultipartUpload {
	id := make([]byte, uploadIDBytes)
	_, _ = rand.Read(id) // crypto/rand.Read never fails.

	upload := &MultipartUpload{
		ID:                 base64.RawURLEncoding.EncodeToString(id),
		Key:                deref(in.Key),
		Initiated:          protocol.SnapshotTime{Time: time.Now().UTC()},
		Metadata:           in.Metadata,
		ContentType:        deref(in.ContentType),
		CacheControl:       deref(in.CacheControl),
		ContentDisposition: deref(in.ContentDisposition),
		ContentEncoding:    deref(in.ContentEncoding),
		ContentLanguage:    deref(in.ContentLanguage),
		Expires:            deref(in.Expires),
		StorageClass:       deref(in.StorageClass),
		ChecksumAlgorithm:  algorithm,
		ChecksumType:       kind,
		Parts:              make(map[int32]*Part),
	}

	if upload.ContentType == "" {
		upload.ContentType = defaultContentType
	}

	if upload.StorageClass == "" {
		upload.StorageClass = storageClassDefault
	}

	return upload
}

// uploadChecksumType checks the checksum algorithm and type a
// CreateMultipartUpload names and returns them, the type defaulted: FULL_OBJECT
// for CRC64NVME and COMPOSITE for the others (provider.py:2337-2363).
func uploadChecksumType(algorithm, kind string) (string, string, error) {
	err := checkChecksumAlgorithm(algorithm)
	if err != nil {
		return "", "", err
	}

	switch {
	case kind != "" && algorithm == "":
		return "", "", s3api.NewInvalidRequest(
			"The x-amz-checksum-type header can only be used with the x-amz-checksum-algorithm header.")
	case algorithm == "":
		return "", "", nil
	case kind == "" && algorithm == algorithmCRC64NVME:
		kind = checksumFullObject
	case kind == "":
		kind = checksumComposite
	default:
	}

	switch {
	case kind == checksumComposite && algorithm == algorithmCRC64NVME:
		return "", "", s3api.NewInvalidRequest(
			"The COMPOSITE checksum type cannot be used with the crc64nvme checksum algorithm.")
	case kind == checksumFullObject && strings.HasPrefix(algorithm, "SHA"):
		return "", "", s3api.NewInvalidRequest(fmt.Sprintf(
			"The FULL_OBJECT checksum type cannot be used with the %s checksum algorithm.", strings.ToLower(algorithm)))
	default:
		return algorithm, kind, nil
	}
}

// UploadPart stores one part, streaming it into a blob while it computes the
// part's ETag and checksum. A Content-MD5 or checksum the body does not match
// leaves the part number as it was.
func (p *Provider) UploadPart(ctx context.Context, in *s3api.UploadPartInput) (*s3api.UploadPartOutput, error) {
	rc, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	target, err := p.uploadOf(rc.AccountID, in.Bucket, in.Key, in.UploadId, in.PartNumber)
	if err != nil {
		return nil, err
	}

	b, upload, number := target.bucket, target.upload, target.number

	contentMD5 := deref(in.ContentMD5)
	if contentMD5 != "" && !validContentMD5(contentMD5) {
		return nil, (&s3api.InvalidDigest{Content_MD5: &contentMD5}).Err("The Content-MD5 you specified was invalid.")
	}

	algorithm, wantChecksum, err := namedChecksum(
		in.ChecksumSHA1, in.ChecksumSHA256, in.ChecksumCRC32, in.ChecksumCRC32C, in.ChecksumCRC64NVME)
	if err != nil {
		return nil, err
	}

	customer := customerKeyOf(in.SSECustomerAlgorithm, in.SSECustomerKey, in.SSECustomerKeyMD5)

	err = checkPartKey(upload, customer)
	if err != nil {
		return nil, err
	}

	body, algorithm, err := streamingBody(rc.Request.Header, in.Body, algorithm)
	if err != nil {
		return nil, err
	}

	if upload.ChecksumAlgorithm != "" && algorithm != upload.ChecksumAlgorithm {
		return nil, s3api.NewInvalidRequest(fmt.Sprintf(
			"Checksum Type mismatch occurred, expected checksum Type: %s, actual checksum Type: %s",
			strings.ToLower(upload.ChecksumAlgorithm), orNull(strings.ToLower(algorithm))))
	}

	// writeBody stores a version; a part is its body, ETag and checksum.
	written := &Version{ChecksumAlgorithm: algorithm}

	err = p.writePart(written, body, wantChecksum, contentMD5)
	if err != nil {
		return nil, err
	}

	part := partOf(number, written)

	err = p.installPart(b, upload, part)
	if err != nil {
		return nil, err
	}

	return partOutput(part, upload, customer), nil
}

// partOutput is the answer to an UploadPart that stored part.
func partOutput(part *Part, upload *MultipartUpload, customer customerKey) *s3api.UploadPartOutput {
	out := &s3api.UploadPartOutput{ETag: new(quoted(part.ETag))}
	out.ServerSideEncryption, out.SSEKMSKeyId, out.BucketKeyEnabled = uploadEncryption(upload)
	out.SSECustomerAlgorithm, out.SSECustomerKeyMD5 = customer.echo()

	c := partChecksums(part)
	out.ChecksumCRC32, out.ChecksumCRC32C, out.ChecksumCRC64NVME = c.crc32, c.crc32c, c.crc64nvme
	out.ChecksumSHA1, out.ChecksumSHA256 = c.sha1, c.sha256

	return out
}

// writePart is writeBody for a part, which checks Content-MD5 itself and
// drops the blob when it differs: unlike PutObject's, the error names the
// digest as the client sent it, in base64 (provider.py:2563-2571).
func (p *Provider) writePart(written *Version, body io.Reader, wantChecksum, contentMD5 string) error {
	err := p.writeBody(written, body, wantChecksum, "")
	if err != nil || contentMD5 == "" {
		return err
	}

	sum, _ := hex.DecodeString(written.ETag) // writeBody wrote the ETag as hex.
	calculated := base64.StdEncoding.EncodeToString(sum)

	if calculated == contentMD5 {
		return nil
	}

	_ = p.blobs.Remove(written.BlobID)

	return (&s3api.BadDigest{ExpectedDigest: &contentMD5, CalculatedDigest: &calculated}).Err(
		"The Content-MD5 you specified did not match what we received.")
}

// AbortMultipartUpload drops an upload and its parts.
func (p *Provider) AbortMultipartUpload(
	ctx context.Context, in *s3api.AbortMultipartUploadInput,
) (*s3api.AbortMultipartUploadOutput, error) {
	rc, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	b, err := p.bucket(rc.AccountID, deref(in.Bucket))
	if err != nil {
		return nil, err
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	b.mu.Lock()

	upload := b.Uploads[deref(in.UploadId)]
	if upload == nil || upload.Key != deref(in.Key) {
		b.mu.Unlock()

		return nil, noSuchUpload(deref(in.UploadId))
	}

	b.removeUpload(upload.ID)
	parts := upload.Parts
	upload.Parts = nil
	b.mu.Unlock()

	for _, part := range parts {
		_ = p.blobs.Remove(part.BlobID)
	}

	return &s3api.AbortMultipartUploadOutput{}, nil
}

// partTarget is the upload and part number a part request names.
type partTarget struct {
	bucket *Bucket
	upload *MultipartUpload
	number int32
}

// uploadOf finds the upload a part request names in its bucket, and checks the
// part number.
func (p *Provider) uploadOf(account string, bucket, key, uploadID *string, partNumber *int32) (partTarget, error) {
	b, err := p.bucket(account, deref(bucket))
	if err != nil {
		return partTarget{}, err
	}

	b.mu.RLock()
	upload := b.Uploads[deref(uploadID)]
	b.mu.RUnlock()

	if upload == nil || upload.Key != deref(key) {
		return partTarget{}, noSuchUpload(deref(uploadID))
	}

	number := int32(0)
	if partNumber != nil {
		number = *partNumber
	}

	if number < 1 || number > maxPartNumber {
		return partTarget{}, invalidArgument("Part number must be an integer between 1 and 10000, inclusive",
			"partNumber", new(strconv.Itoa(int(number))))
	}

	return partTarget{bucket: b, upload: upload, number: number}, nil
}

// installPart makes part the upload's part of its number, once its body is
// stored. The part it replaces loses its body. When the upload or its bucket
// went meanwhile, the new body goes instead.
func (p *Provider) installPart(b *Bucket, upload *MultipartUpload, part *Part) error {
	p.transfer.RLock()
	defer p.transfer.RUnlock()

	b.mu.Lock()

	switch {
	case b.gone:
		b.mu.Unlock()
		_ = p.blobs.Remove(part.BlobID)

		return noSuchBucket(b.Name)
	case b.Uploads[upload.ID] != upload:
		b.mu.Unlock()
		_ = p.blobs.Remove(part.BlobID)

		return noSuchUpload(upload.ID)
	default:
	}

	replaced := upload.Parts[part.Number]
	upload.Parts[part.Number] = part
	b.mu.Unlock()

	if replaced != nil {
		_ = p.blobs.Remove(replaced.BlobID)
	}

	return nil
}

// partOf is the part that a written body makes.
func partOf(number int32, written *Version) *Part {
	part := &Part{
		Number:       number,
		BlobID:       written.BlobID,
		Size:         written.Size,
		ETag:         written.ETag,
		LastModified: written.LastModified,
	}

	if written.ChecksumAlgorithm != "" {
		part.ChecksumAlgorithm = written.ChecksumAlgorithm
		part.ChecksumValue = written.ChecksumValue
	} else {
		// writeBody hashed the body with CRC64NVME, the default.
		part.BodyCRC64NVME = written.ChecksumValue
	}

	return part
}

// partChecksums returns the checksum of a part in the member of its algorithm.
func partChecksums(part *Part) checksumFields {
	return checksumsOf(&Version{ChecksumAlgorithm: part.ChecksumAlgorithm, ChecksumValue: part.ChecksumValue})
}

// hasCurrentObject reports whether key has a current version that is not a
// delete marker. The caller holds b.mu.
func hasCurrentObject(b *Bucket, key string) bool {
	return isLive(b.Objects[key])
}

// isLive reports whether object, a key's version chain, has a current version
// that is not a delete marker. A nil object has none.
func isLive(object *Object) bool {
	return object != nil && object.current() != nil && !object.current().DeleteMarker
}

// partsOf returns the upload's parts sorted by number.
func partsOf(upload *MultipartUpload) []*Part {
	parts := make([]*Part, 0, len(upload.Parts))
	for _, part := range upload.Parts {
		parts = append(parts, part)
	}

	slices.SortFunc(parts, func(a, b *Part) int { return int(a.Number) - int(b.Number) })

	return parts
}

// copyBlobs streams the blobs into w in order and closes them.
func copyBlobs(w io.Writer, readers []io.ReadSeekCloser) error {
	defer func() {
		for _, r := range readers {
			_ = r.Close()
		}
	}()

	for _, r := range readers {
		_, err := io.Copy(w, r)
		if err != nil {
			return fmt.Errorf("assemble parts: %w", err)
		}
	}

	return nil
}

// copyBlobsCRC64NVME is copyBlobs for a full-object CRC64NVME: it returns the
// CRC of the whole body, combined from the CRC each part kept. A part without
// one is hashed as it is copied, so the answer is the same either way.
func copyBlobsCRC64NVME(w io.Writer, readers []io.ReadSeekCloser, parts []*Part) (uint64, error) {
	defer func() {
		for _, r := range readers {
			_ = r.Close()
		}
	}()

	var total uint64

	for i, r := range readers {
		var (
			crc uint64
			n   int64
			err error
		)

		stored, ok := decodeCRC64(parts[i].crc64nvme())
		if ok {
			n, err = io.Copy(w, r)
			crc = stored
		} else {
			h := crc64.New(crc64NVMETable)
			n, err = io.Copy(io.MultiWriter(w, h), r)
			crc = h.Sum64()
		}

		if err != nil {
			return 0, fmt.Errorf("assemble parts: %w", err)
		}

		if i == 0 {
			total = crc
		} else {
			total = combineCRC64NVME(total, crc, n)
		}
	}

	return total, nil
}

func orNull(s string) string {
	if s == "" {
		return "null"
	}

	return s
}

func noSuchUpload(id string) error {
	return (&s3api.NoSuchUpload{UploadId: &id}).Err("The specified upload does not exist. " +
		"The upload ID may be invalid, or the upload may have been aborted or completed.")
}

// owner is the Owner and Initiator every upload reports, as
// get_owner_for_account_id returns it.
func owner() (*s3api.Owner, *s3api.Initiator) {
	return &s3api.Owner{ID: new(ownerID)}, &s3api.Initiator{ID: new(ownerID), DisplayName: new(initiatorName)}
}

func timeOf(t time.Time) *protocol.Time {
	return &protocol.Time{Time: t}
}
