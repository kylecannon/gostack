package lambda_test

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// imageURI and otherImageURI are the images the image tests name.
const (
	imageURI      = "123456789012.dkr.ecr.us-east-1.amazonaws.com/repo:v1"
	otherImageURI = "123456789012.dkr.ecr.us-east-1.amazonaws.com/repo:v2"
)

// resolved is the ResolvedImageUri gostack gives uri: the repository by the
// digest of the URI, as LocalStack writes it.
func resolved(uri, repo string) string {
	sum := sha256.Sum256([]byte(uri))

	return repo + "@sha256:" + hex.EncodeToString(sum[:])
}

// TestImageFunction creates an Image function, reads its image back from
// GetFunction, and points it at another image with UpdateFunctionCode.
func TestImageFunction(t *testing.T) {
	_, c := newProvider(t, time.Hour)

	const repo = "123456789012.dkr.ecr.us-east-1.amazonaws.com/repo"

	created := c.ok(http.StatusCreated, http.MethodPost, functionsPath, obj{
		fieldFunctionName: "img", fieldRole: role, "PackageType": "Image",
		fieldCode:     obj{fieldImageURI: imageURI},
		"ImageConfig": obj{"Command": []string{"app.handler"}, "WorkingDirectory": "/app"},
	})
	assert.Equal(t, "Image", created["PackageType"])
	assert.NotContains(t, created, "Runtime")
	assert.NotContains(t, created, "Handler")
	assert.Equal(t, obj{"Command": []any{"app.handler"}, "WorkingDirectory": "/app"},
		member(t, member(t, created, "ImageConfigResponse"), "ImageConfig"))

	c.active("img")

	got := c.ok(http.StatusOK, http.MethodGet, functionsPath+"/img", nil)
	assert.Equal(t, obj{
		"RepositoryType": "ECR", fieldImageURI: imageURI, "ResolvedImageUri": resolved(imageURI, repo),
	}, member(t, got, fieldCode))

	updated := c.ok(http.StatusOK, http.MethodPut, functionsPath+"/img/code", obj{fieldImageURI: otherImageURI})
	assert.Equal(t, "InProgress", updated["LastUpdateStatus"])
	c.active("img")

	got = c.ok(http.StatusOK, http.MethodGet, functionsPath+"/img", nil)
	assert.Equal(t, otherImageURI, member(t, got, fieldCode)[fieldImageURI])
	assert.Equal(t, resolved(otherImageURI, repo), member(t, got, fieldCode)["ResolvedImageUri"])

	c.fail(http.StatusBadRequest, http.MethodPut, functionsPath+"/img/code", obj{fieldZipFile: zipOf(t, "x")},
		"InvalidParameterValueException", "Please provide ImageUri when updating a function with packageType Image.")

	c.create("zip", zipOf(t, "x"), nil)
	c.active("zip")
	c.fail(http.StatusBadRequest, http.MethodPut, functionsPath+"/zip/code", obj{fieldImageURI: imageURI},
		"InvalidParameterValueException", "Please don't provide ImageUri when updating a function with packageType Zip.")

	c.fail(http.StatusInternalServerError, http.MethodPost, functionsPath, obj{
		fieldFunctionName: "noimage", fieldRole: role, "PackageType": "Image", fieldCode: obj{},
	}, "ServiceException", "An image is required when the package type is set to 'image'")
}
