package main

import (
	"github.com/kylecannon/gostack/internal/service"
	gostacksns "github.com/kylecannon/gostack/internal/service/sns"
	gostacksqs "github.com/kylecannon/gostack/internal/service/sqs"
)

// SNS delivers to SQS, and serves its signing certificate on a protocol route
// the gateway mounts.
var _ = serveGostack(serviceSNS, func() gostackServices {
	topics := gostacksns.New(nil, func(string) {})

	return gostackServices{
		regs:     []service.Registration{topics.Registration(), gostacksqs.New(nil, func(string) {}).Registration()},
		internal: topics.MountProtocol,
	}
})
