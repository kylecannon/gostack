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

var errNotReady = errors.New("container not ready")

// container is one target started for the run.
type container struct {
	name     string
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

// startContainer runs image detached as name, publishes the edge port on a
// free loopback port and waits until /_localstack/health answers 200. A
// leftover container of the same name, from an interrupted run, is removed
// first.
func startContainer(ctx context.Context, name, image string) (*container, error) {
	removeContainer(ctx, name)

	_, err := docker(ctx, "run", "-d", "--name", name, "-p", "127.0.0.1::4566",
		"-e", "DISABLE_EVENTS=1", "-e", "GOSTACK_DISABLE_EVENTS=1", image)
	if err != nil {
		return nil, err
	}

	c := &container{name: name}

	port, err := docker(ctx, "port", name, edgePort)
	if err != nil {
		removeContainer(ctx, name)

		return nil, err
	}

	host, _, _ := strings.Cut(port, "\n")
	c.endpoint = "http://" + strings.TrimSpace(host)

	err = awaitHealth(ctx, c.endpoint, readyTimeout)
	if err != nil {
		logs, _ := docker(ctx, "logs", "--tail", "40", name)
		removeContainer(ctx, name)

		return nil, fmt.Errorf("%s (%s): %w\n%s", name, image, err, logs)
	}

	return c, nil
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

// removeContainer removes a container and its anonymous volumes. It runs after
// a cancelled context too, so an interrupt leaves nothing behind.
func removeContainer(ctx context.Context, name string) {
	_, _ = docker(context.WithoutCancel(ctx), "rm", "-f", "-v", name)
}
