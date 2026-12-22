package lambda_test

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/container"
	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// imageURI and otherImageURI are the images the image tests name.
const (
	imageURI      = "123456789012.dkr.ecr.us-east-1.amazonaws.com/repo:v1"
	otherImageURI = "123456789012.dkr.ecr.us-east-1.amazonaws.com/repo:v2"
)

// The image tests' entrypoint script and working directories: an AWS base
// image's, and the one a test's ImageConfig names.
const (
	entryScript = "/lambda-entrypoint.sh"
	taskDir     = "/var/task"
	appDir      = "/app"
)

// imageFunction is the name of the image tests' function.
const imageFunction = "img"

// appHandler is the handler an image test's CMD or Command names.
const appHandler = "app.handler"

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
		fieldFunctionName: imageFunction, fieldRole: role, fieldPackageType: packageImage,
		fieldCode:     obj{fieldImageURI: imageURI},
		"ImageConfig": obj{fieldCommand: []string{appHandler}, fieldWorkingDir: appDir},
	})
	assert.Equal(t, packageImage, created[fieldPackageType])
	assert.NotContains(t, created, fieldRuntime)
	assert.NotContains(t, created, "Handler")
	assert.Equal(t, obj{fieldCommand: []any{appHandler}, fieldWorkingDir: appDir},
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
		fieldFunctionName: "noimage", fieldRole: role, fieldPackageType: packageImage, fieldCode: obj{},
	}, "ServiceException", "An image is required when the package type is set to 'image'")
}

// TestImageFunctionInvoke: an Image function runs in its own image, on the
// image's platform, with lambda-runtime-init as entrypoint running the
// image's ENTRYPOINT and CMD in its WORKDIR, each replaced by the function's
// ImageConfig where it sets one, and no code copied in.
func TestImageFunctionInvoke(t *testing.T) {
	tests := []struct {
		name        string
		giveConfig  obj
		wantCmd     []string
		wantWorkDir string
	}{
		{
			name:        "image defaults",
			wantCmd:     []string{entryScript, appHandler},
			wantWorkDir: taskDir,
		},
		{
			name:        "command and working directory overridden",
			giveConfig:  obj{fieldCommand: []string{"other.handler"}, fieldWorkingDir: appDir},
			wantCmd:     []string{entryScript, "other.handler"},
			wantWorkDir: appDir,
		},
		{
			name:        "entrypoint overridden",
			giveConfig:  obj{"EntryPoint": []string{"/custom", "--flag"}},
			wantCmd:     []string{"/custom", "--flag", appHandler},
			wantWorkDir: taskDir,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newFakeEngine()
			fake.recordCopies = true
			fake.images = map[string]container.ImageConfig{imageURI: {
				Entrypoint: []string{entryScript}, Cmd: []string{appHandler}, WorkingDir: taskDir,
			}}
			_, c := newInvoker(t, fake, time.Hour)

			body := obj{
				fieldFunctionName: imageFunction, fieldRole: role, fieldPackageType: packageImage,
				fieldCode: obj{fieldImageURI: imageURI}, fieldArchitectures: []string{"arm64"},
			}
			if tt.giveConfig != nil {
				body["ImageConfig"] = tt.giveConfig
			}

			c.ok(http.StatusCreated, http.MethodPost, functionsPath, body)
			c.active("img")

			got := c.invoke("img", `{"image":true}`)
			require.Equal(t, http.StatusOK, got.status, got.body)
			assert.JSONEq(t, `{"image":true}`, got.body)

			spec := fake.specOf()
			assert.Equal(t, imageURI, spec.Image)
			assert.Equal(t, []string{"/var/rapid/init"}, spec.Entrypoint)
			assert.Equal(t, tt.wantCmd, spec.Cmd)
			assert.Equal(t, tt.wantWorkDir, spec.WorkingDir)
			assert.Equal(t, container.Platform{}, spec.Platform, "the image's own platform")
			assert.NotContains(t, fake.envOf(), "_HANDLER", "the handler comes from the command")

			for _, cp := range fake.copied() {
				assert.False(t, strings.HasPrefix(cp.path, "/var/task/"), "no code is copied into an image: %s", cp.path)
			}

			fake.mu.Lock()
			assert.Equal(t, []string{imageURI + "|" + container.Platform{}.String()}, fake.ensured)
			fake.mu.Unlock()
		})
	}
}

// TestImageFunctionMissingImage: an image the daemon lacks and cannot pull
// answers the invocation's ServiceException, naming the image and the pull.
func TestImageFunctionMissingImage(t *testing.T) {
	fake := newFakeEngine()
	_, c := newInvoker(t, fake, time.Hour)

	c.ok(http.StatusCreated, http.MethodPost, functionsPath, obj{
		fieldFunctionName: imageFunction, fieldRole: role, fieldPackageType: packageImage,
		fieldCode: obj{fieldImageURI: imageURI},
	})
	c.active("img")

	got := c.invoke("img", `{}`)
	assert.Equal(t, http.StatusInternalServerError, got.status, got.body)
	assert.Contains(t, got.body, "ServiceException")
	assert.Contains(t, got.body, "pull "+imageURI+": pull access denied for "+imageURI)
	assert.Zero(t, fake.createdCount())
}

// TestImageFunctionImageRemoved: an image removed after its pull (docker rmi)
// is pulled again, once, before the function's next start; one that the
// pull cannot bring back answers the pull's failure.
func TestImageFunctionImageRemoved(t *testing.T) {
	config := container.ImageConfig{Entrypoint: []string{entryScript}, Cmd: []string{appHandler}, WorkingDir: taskDir}

	fake := newFakeEngine()
	fake.registry = map[string]container.ImageConfig{imageURI: config}
	p, c := newInvoker(t, fake, time.Hour)

	c.ok(http.StatusCreated, http.MethodPost, functionsPath, obj{
		fieldFunctionName: imageFunction, fieldRole: role, fieldPackageType: packageImage,
		fieldCode: obj{fieldImageURI: imageURI},
	})
	c.active(imageFunction)

	got := c.invoke(imageFunction, `{}`)
	require.Equal(t, http.StatusOK, got.status, got.body)

	// Drop the environment so the next invocation starts a container.
	lambda.RemoveIdle(p)
	fake.loseImage(imageURI)

	got = c.invoke(imageFunction, `{}`)
	require.Equal(t, http.StatusOK, got.status, got.body)
	assert.Equal(t, []string{entryScript, appHandler}, fake.specOf().Cmd)

	fake.mu.Lock()
	assert.Equal(t, 1, fake.pulls, "EnsureImage remembered the first pull")
	assert.Equal(t, 1, fake.repulls)
	fake.registry = nil
	fake.mu.Unlock()

	lambda.RemoveIdle(p)
	fake.loseImage(imageURI)

	got = c.invoke(imageFunction, `{}`)
	assert.Equal(t, http.StatusInternalServerError, got.status, got.body)
	assert.Contains(t, got.body, "pull "+imageURI+": pull access denied")
	assert.Equal(t, 2, fake.createdCount(), "no container without its image")
}
