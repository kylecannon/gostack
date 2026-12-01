package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"time"
)

const (
	dockerBin = "docker"
	// edgePort is the port both images serve on inside the container.
	edgePort = "4566/tcp"
	// readyTimeout bounds the wait for a container's health endpoint.
	readyTimeout = 3 * time.Minute
	// pollInterval is how often the health endpoint is polled.
	pollInterval = 500 * time.Millisecond
	// healthTimeout bounds one health request.
	healthTimeout = 2 * time.Second
)

var (
	errNotReady = errors.New("container not ready")
	// errTargetDied reports a container that was not running after the run: its
	// answers from after it went are not the image's.
	errTargetDied = errors.New("the target container died during the run")
)

// container is one target this run created. It is only ever addressed by its
// ID, so the run never touches a container it did not create.
type container struct {
	id       string
	name     string
	image    string
	imageID  string
	endpoint string
}

// docker runs the docker CLI and returns its stdout.
func docker(ctx context.Context, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, dockerBin, args...) //nolint:gosec // the arguments are built by this program
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}

	return strings.TrimSpace(stdout.String()), nil
}

// startContainer creates and starts image as name, publishes the edge port on
// a free loopback port and waits until /_localstack/health answers 200. The
// image must already be present: it is never pulled, so the run measures the
// image that was built. A container of the same name, another run's, makes
// the create fail and is left alone.
func startContainer(ctx context.Context, name, image string) (*container, error) {
	imageID, err := docker(ctx, "image", "inspect", "--format", "{{.Id}}", image)
	if err != nil {
		return nil, fmt.Errorf("image %s is not present; build it first (the harness never pulls): %w", image, err)
	}

	id, err := docker(ctx, "create", "--pull=never", "--name", name, "-p", "127.0.0.1::4566",
		"-e", "DISABLE_EVENTS=1", "-e", "GOSTACK_DISABLE_EVENTS=1", image)
	if err != nil {
		return nil, err
	}

	c := &container{id: id, name: name, image: image, imageID: imageID}

	err = c.start(ctx)
	if err != nil {
		c.remove(ctx)

		return nil, err
	}

	return c, nil
}

func (c *container) start(ctx context.Context) error {
	_, err := docker(ctx, "start", c.id)
	if err != nil {
		return err
	}

	port, err := docker(ctx, "port", c.id, edgePort)
	if err != nil {
		return err
	}

	host, _, _ := strings.Cut(port, "\n")
	c.endpoint = "http://" + strings.TrimSpace(host)

	err = awaitHealth(ctx, c.endpoint, readyTimeout)
	if err != nil {
		logs, _ := docker(ctx, "logs", "--tail", "40", c.id)

		return fmt.Errorf("%s (%s): %w\n%s", c.name, c.image, err, logs)
	}

	return nil
}

// awaitHealth polls the health endpoint until it answers 200.
func awaitHealth(ctx context.Context, endpoint string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	client := &http.Client{Timeout: healthTimeout}

	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/_localstack/health", http.NoBody)
		if err != nil {
			return fmt.Errorf("health request: %w", err)
		}

		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()

			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("%w after %s", errNotReady, timeout)
		case <-ticker.C:
		}
	}
}

// alive returns errTargetDied unless the container is still running.
func (c *container) alive(ctx context.Context) error {
	state, err := docker(context.WithoutCancel(ctx), "inspect", "--format",
		"{{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}}", c.id)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", errTargetDied, c.name, err)
	}

	if !strings.HasPrefix(state, "running ") {
		return fmt.Errorf("%w: %s is %s (status, exit code, OOM-killed)", errTargetDied, c.name, state)
	}

	return nil
}

// remove removes the container and its anonymous volumes. It runs after a
// cancelled context too, so an interrupt leaves nothing behind.
func (c *container) remove(ctx context.Context) {
	_, _ = docker(context.WithoutCancel(ctx), "rm", "-f", "-v", c.id)
}
