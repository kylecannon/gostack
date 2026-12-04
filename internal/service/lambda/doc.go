// Package lambda implements Lambda's control plane: functions created from a
// zip in the request, a zip in S3 or a container image URI; their code and
// configuration updates; published versions; aliases with weighted routing;
// and tags. Invoke and every other operation answer 501 through the generated
// Unimplemented.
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
// image package stores its URI only; no image is pulled.
package lambda
