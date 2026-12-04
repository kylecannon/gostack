// Package iam implements the part of IAM that Lambda and Step Functions
// callers use: roles with their inline and attached policies, customer managed
// policies with their versions, the tags of both, and users with their access
// keys, whose secrets persist in plaintext. Nothing is enforced, as
// in LocalStack Community: a policy is stored and returned, never evaluated.
// Every other IAM operation answers 501 through the generated Unimplemented.
//
// IAM is global. Each account has one State, kept under the region "global"
// as STS keeps its sessions, so a role created through one region is found
// through every other. An ARN takes its partition from the region of the call
// that created the resource.
//
// Policy documents are stored as sent and returned URL-encoded, as AWS returns
// them; boto3 decodes them back.
package iam
