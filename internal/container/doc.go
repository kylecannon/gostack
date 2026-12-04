// Package container starts and removes containers through the Docker Engine
// API, over the socket a compose file mounts at /var/run/docker.sock (or
// DOCKER_HOST). Lambda runs its functions in containers it starts here, as
// LocalStack does.
//
// It holds no goroutine of its own: every call runs on its caller's, and a
// tar stream (Zip, File) is written by a goroutine that ends when its reader
// is read to the end or closed.
package container
