// Package lambda implements Lambda's control plane: functions created from a
// zip in the request, a zip in S3 or a container image URI; their code and
// configuration updates; published versions; aliases with weighted routing;
// and tags; Invoke, InvokeWithResponseStream and InvokeAsync, and the
// settings applications put on a function. The long tail, capacity
// providers, function scaling configs and durable executions, answers 501
// through the generated Unimplemented.
//
// Invoke runs a function in a container of AWS's public runtime image,
// started through the Docker socket (internal/container), with LocalStack's
// lambda-runtime-init copied in as its entrypoint (runtime.go). The init
// reports to the /_localstack_lambda/ routes (callbacks.go): ready at start,
// then each invocation's logs and result. A container serves one invocation
// at a time and waits idle for the next, on a timer, until
// LAMBDA_KEEPALIVE_MS ends, or is removed at once when it is 0; Close removes
// every one. The output goes to the
// log group /aws/lambda/<name> through CloudWatch Logs in this process.
// Without Docker, Invoke answers ResourceConflictException, as LocalStack
// does for a function whose runtime cannot start.
//
// A version moves Pending to Active after it is created, and its
// LastUpdateStatus InProgress to Successful after an update, on a timer per
// version (transition.go). A call that changes a version while it is in
// transition is refused with ResourceConflictException, as AWS refuses it.
//
// A zip package is stored as a blob, never in the snapshot: the snapshot
// names it by id, and the persistence engine keeps the blobs a snapshot names
// as its assets. GetFunction's Code.Location is a URL under the developer
// prefix that serves the blob, so a client downloads the zip it uploaded. An
// image package stores its URI, and Invoke runs that image with the init as
// its entrypoint and the image's own ENTRYPOINT and CMD, or ImageConfig's, as
// the bootstrap: the daemon's copy when it has one, else a pull.
package lambda
