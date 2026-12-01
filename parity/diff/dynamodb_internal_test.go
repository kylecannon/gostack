package main

import (
	"github.com/kylecannon/gostack/internal/service"
	gostackddb "github.com/kylecannon/gostack/internal/service/dynamodb"
)

var _ = serveGostack(serviceDynamoDB, func() gostackServices {
	return gostackServices{regs: []service.Registration{
		gostackddb.New(func() gostackddb.Settings { return gostackddb.Settings{} }, func(string) {}).Registration(),
	}}
})
