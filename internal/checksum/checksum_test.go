package checksum_test

import (
	"testing"

	"github.com/kylecannon/gostack/internal/checksum"
	"github.com/stretchr/testify/require"
)

// The sums of "text data" are botocore 1.42.59's, with awscrt for the CRCs.
func TestNew(t *testing.T) {
	t.Parallel()

	for algorithm, want := range map[string]string{
		"CRC32":     "0Q/6SA==",
		"CRC32C":    "xVE8wQ==",
		"CRC64NVME": "8hJx6ncfQzQ=",
		"SHA1":      "Qxilp4rPCP92BwRdgtBB++PXwt0=",
		"SHA256":    "qjPZ8c8f+JrnFxeNHWhW2zKLjuFAcJt6uxx2P+52DD0=",
		"sha256":    "qjPZ8c8f+JrnFxeNHWhW2zKLjuFAcJt6uxx2P+52DD0=",
	} {
		h := checksum.New(algorithm)
		require.NotNil(t, h, algorithm)

		_, _ = h.Write([]byte("text data"))
		require.Equal(t, want, checksum.Encode(h), algorithm)
	}

	require.Nil(t, checksum.New("MD5"))
}
