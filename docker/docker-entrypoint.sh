#!/bin/sh
# LocalStack's image starts from /usr/local/bin/docker-entrypoint.sh, and
# Testcontainers for Java's LocalStack module runs that path from its own start
# script. Here it only hands over to gostack with the same arguments.
exec gostack "$@"
