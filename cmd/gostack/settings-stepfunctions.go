package main

import (
	"github.com/kylecannon/gostack/internal/config"
	"github.com/kylecannon/gostack/internal/service/stepfunctions"
)

// stepfunctionsSettings maps the configuration onto the settings of the Step
// Functions provider.
func stepfunctionsSettings(current *config.Settings) stepfunctions.Settings {
	return stepfunctions.Settings{MockConfig: current.SFNMockConfig}
}
