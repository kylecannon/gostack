package main

import "github.com/kylecannon/gostack/internal/config"

// iamSettings maps the configuration onto the one setting of the IAM
// registration: whether a user's access key ID has the prefix of a real one.
func iamSettings(current *config.Settings) bool {
	return current.ParityAWSAccessKeyID
}
