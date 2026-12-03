package main

import (
	"github.com/kylecannon/gostack/internal/service"
	gostacksqs "github.com/kylecannon/gostack/internal/service/sqs"
)

// SQS has no corpus; the SNS cases need it (sns.go), so it is served beside them.
var _ = serveGostack(serviceSQS, func() gostackServices {
	return gostackServices{regs: []service.Registration{gostacksqs.New(nil, func(string) {}).Registration()}}
})
