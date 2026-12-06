// Package container starts and removes containers through the Docker Engine
// API, over the socket a compose file mounts at /var/run/docker.sock (or
// DOCKER_HOST). Lambda runs its functions in containers it starts here, as
// LocalStack does.
//
// Every call runs on its caller's goroutine but an image pull, which runs on
// one of its own until it ends, so a caller that goes away does not end the
// pull others wait for; Docker.Close ends and waits for it. A tar stream
// (Zip, File) is written by a goroutine that ends when its reader is read to
// the end or closed.
package container
