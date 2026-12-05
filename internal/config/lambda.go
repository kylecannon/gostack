package config

import (
	"fmt"
	"strconv"
	"time"
)

// Lambda is the settings of the containers Lambda runs functions in, as
// LocalStack's config.py reads them.
type Lambda struct {
	// MainContainerName is MAIN_CONTAINER_NAME, "localstack-main" by default:
	// the container a function's container finds gostack by, and the start of
	// its name.
	MainContainerName string
	// DockerNetwork is LAMBDA_DOCKER_NETWORK: the networks, comma-separated, a
	// function's container joins.
	DockerNetwork string
	// HostnameFromLambda is HOSTNAME_FROM_LAMBDA: the host a function reaches
	// gostack by.
	HostnameFromLambda string
	// KeepAlive is LAMBDA_KEEPALIVE_MS, 600 000 ms by default: how long a
	// container waits idle before it is removed.
	KeepAlive time.Duration
	// StartupTimeout is LAMBDA_RUNTIME_ENVIRONMENT_TIMEOUT, 20 s by default:
	// how long a container has to report ready.
	StartupTimeout time.Duration
	// InitBinPath is LAMBDA_INIT_BIN_PATH: lambda-runtime-init, which is
	// copied into every function's container. Empty means the image's own.
	InitBinPath string
	// RetryBaseDelay is LAMBDA_RETRY_BASE_DELAY_SECONDS (environment variable
	// LAMBDA_RETRY_BASE_DELAY), 60 s by default: an asynchronous invocation's
	// n-th retry waits n times it.
	RetryBaseDelay time.Duration
}

// The defaults of the Lambda settings.
const (
	defaultMainContainerName     = "localstack-main"
	defaultLambdaKeepAliveMS     = 600_000
	defaultLambdaStartup         = 20
	defaultLambdaRetryBaseDelayS = 60
)

// parseLambda reads the Lambda settings into out. A number Python's int()
// refuses stops the start, as it stops LocalStack's.
func parseLambda(get lookup, out *Settings) error {
	out.Lambda = Lambda{
		MainContainerName:  get(varMainContainerName),
		DockerNetwork:      get(varLambdaDockerNetwork),
		HostnameFromLambda: get(varHostnameFromLambda),
		InitBinPath:        get(varLambdaInitBinPath),
	}

	if out.Lambda.MainContainerName == "" {
		out.Lambda.MainContainerName = defaultMainContainerName
	}

	keepAlive, err := intOr(get, varLambdaKeepAliveMS, defaultLambdaKeepAliveMS)
	if err != nil {
		return err
	}

	startup, err := intOr(get, varLambdaRuntimeEnvTimeout, defaultLambdaStartup)
	if err != nil {
		return err
	}

	if startup == 0 {
		startup = defaultLambdaStartup
	}

	retryDelay, err := intOr(get, varLambdaRetryBaseDelay, defaultLambdaRetryBaseDelayS)
	if err != nil {
		return err
	}

	out.Lambda.RetryBaseDelay = time.Duration(retryDelay) * time.Second

	out.Lambda.KeepAlive = time.Duration(keepAlive) * time.Millisecond
	out.Lambda.StartupTimeout = time.Duration(startup) * time.Second

	return nil
}

// intOr is the integer variable name holds, or def when it is empty.
func intOr(get lookup, name string, def int64) (int64, error) {
	value := get(name)
	if value == "" {
		return def, nil
	}

	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not an integer", name, value)
	}

	return n, nil
}
