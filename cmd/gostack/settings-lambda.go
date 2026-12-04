package main

import (
	"github.com/kylecannon/gostack/internal/config"
	"github.com/kylecannon/gostack/internal/service/lambda"
)

// lambdaSettings maps the configuration onto the settings of the Lambda
// provider.
func lambdaSettings(current *config.Settings) lambda.Settings {
	return lambda.Settings{Host: current.LocalstackHost.String()}
}
