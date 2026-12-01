package s3_test

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"hash/crc64"
	"net/http"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nvmeTable is the CRC-64/NVME table: the reflected polynomial AWS names for
// its CRC64NVME checksum.
var nvmeTable = crc64.MakeTable(0x9a6c9329ac4bc9b5)

// wantNVME is the base64 x-amz-checksum-crc64nvme of body.
func wantNVME(body []byte) string {
	return base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint64(nil, crc64.Checksum(body, nvmeTable)))
}

// assertNVME checks that the completion answer, GetObject and HeadObject all
// carry the CRC64NVME of body, and that GetObject serves body itself: the
// checksum comes from the parts' kept CRCs, not from the bytes copied.
func assertNVME(t *testing.T, s *server, done completed, body []byte) {
	t.Helper()

	want := wantNVME(body)
	assert.Equal(t, want, done.ChecksumCRC64)

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		got := s.do(call{
			method: method, target: multipartKey, region: regionUSEast1,
			header: map[string]string{headerChecksumMode: checksumModeOn},
		})
		require.Equal(t, http.StatusOK, got.status, method)
		assert.Equal(t, want, got.header.Get("X-Amz-Checksum-Crc64nvme"), method)

		if method == http.MethodGet {
			assert.True(t, bytes.Equal(body, got.body), "GetObject served another body")
		}
	}
}

func TestCompletedObjectChecksumIsTheCRC64NVMEOfItsBody(t *testing.T) {
	first, second := bytes.Repeat([]byte("ab"), partSize/2), []byte("tail of the object")

	t.Run("default parts", func(t *testing.T) {
		s := newServer(t)
		createBucket(t, s)

		id := startUpload(t, s, multipartKey, nil)
		etags := []string{putPart(t, s, id, 1, first, nil), putPart(t, s, id, 2, second, nil)}

		got := complete(s, id, completeBody(etags), nil)
		require.Equal(t, http.StatusOK, got.status, string(got.body))
		assertNVME(t, s, decodeXML[completed](t, got), slices.Concat(first, second))
	})

	t.Run("a copied range", func(t *testing.T) {
		s := newServer(t)
		createBucket(t, s)

		source := bytes.Repeat([]byte("0123456789"), partSize/5)
		require.Equal(t, http.StatusOK, s.do(call{
			method: http.MethodPut, target: sourcePath, region: regionUSEast1, body: source,
		}).status)

		id := startUpload(t, s, multipartKey, nil)
		copied := s.do(call{
			method: http.MethodPut, target: multipartKey + "?partNumber=1&uploadId=" + id, region: regionUSEast1,
			header: map[string]string{
				headerCopySource: sourcePath, headerCopySourceRange: "bytes=3-" + strconv.Itoa(partSize+2),
			},
		})
		require.Equal(t, http.StatusOK, copied.status, string(copied.body))

		var result struct {
			ETag string `xml:"ETag"`
		}
		require.NoError(t, xml.Unmarshal(copied.body, &result))

		etags := []string{result.ETag, putPart(t, s, id, 2, second, nil)}

		got := complete(s, id, completeBody(etags), nil)
		require.Equal(t, http.StatusOK, got.status, string(got.body))
		assertNVME(t, s, decodeXML[completed](t, got), slices.Concat(source[3:partSize+3], second))
	})

	t.Run("a part uploaded again under its number", func(t *testing.T) {
		s := newServer(t)
		createBucket(t, s)

		id := startUpload(t, s, multipartKey, nil)
		putPart(t, s, id, 1, bytes.Repeat([]byte("x"), partSize), nil)

		etags := []string{putPart(t, s, id, 1, first, nil), putPart(t, s, id, 2, second, nil)}

		got := complete(s, id, completeBody(etags), nil)
		require.Equal(t, http.StatusOK, got.status, string(got.body))
		assertNVME(t, s, decodeXML[completed](t, got), slices.Concat(first, second))
	})

	t.Run("after a snapshot restore", func(t *testing.T) {
		s, provider := newServerWithProvider(t)
		createBucket(t, s)

		id := startUpload(t, s, multipartKey, nil)
		etags := []string{putPart(t, s, id, 1, first, nil), putPart(t, s, id, 2, second, nil)}

		var saved bytes.Buffer
		require.NoError(t, provider.Snapshot(&saved))

		require.NoError(t, provider.Restore(bytes.NewReader(saved.Bytes())))

		got := complete(s, id, completeBody(etags), nil)
		require.Equal(t, http.StatusOK, got.status, string(got.body))
		assertNVME(t, s, decodeXML[completed](t, got), slices.Concat(first, second))
	})
}
