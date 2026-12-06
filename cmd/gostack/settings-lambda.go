package main

import (
	"github.com/kylecannon/gostack/internal/config"
	"github.com/kylecannon/gostack/internal/service/lambda"
)

// lambdaSettings maps the configuration onto the settings of the Lambda
// provider.
func lambdaSettings(current *config.Settings) lambda.Settings {
	l := current.Lambda

	return lambda.Settings{
		Host:               current.LocalstackHost.String(),
		GatewayPort:        current.GatewayListen[0].Port,
		InDocker:           current.InDocker,
		MainContainerName:  l.MainContainerName,
		DockerNetwork:      l.DockerNetwork,
		HostnameFromLambda: l.HostnameFromLambda,
		KeepAlive:          l.KeepAlive,
		StartupTimeout:     l.StartupTimeout,
		InitPath:           l.InitBinPath,
		RetryBaseDelay:     l.RetryBaseDelay,
		DockerFlags:        l.DockerFlags,
		IgnoreArchitecture: l.IgnoreArchitecture,
		InitUser:           l.InitUser,
		MaxPayloadSize:     l.MaxPayloadSize,
	}
}
