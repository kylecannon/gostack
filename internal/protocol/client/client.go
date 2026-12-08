// Package client calls a generated service the way botocore does as a
// client: it builds the request of any protocol a service speaks from that
// service's model and reads a successful answer back as botocore parses it.
// Parameters and answers are internal/pyjson values; an answer holds a
// timestamp as a time.Time and a blob as its []byte. The call itself goes
// through internal/inproc.
package client

import (
	crand "crypto/rand"
	"encoding/hex"
	"sync"

	dynamodbapi "github.com/kylecannon/gostack/internal/api/dynamodb"
	dynamodbstreamsapi "github.com/kylecannon/gostack/internal/api/dynamodbstreams"
	iamapi "github.com/kylecannon/gostack/internal/api/iam"
	kmsapi "github.com/kylecannon/gostack/internal/api/kms"
	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
	logsapi "github.com/kylecannon/gostack/internal/api/logs"
	s3api "github.com/kylecannon/gostack/internal/api/s3"
	secretsmanagerapi "github.com/kylecannon/gostack/internal/api/secretsmanager"
	sesapi "github.com/kylecannon/gostack/internal/api/ses"
	snsapi "github.com/kylecannon/gostack/internal/api/sns"
	sqsapi "github.com/kylecannon/gostack/internal/api/sqs"
	ssmapi "github.com/kylecannon/gostack/internal/api/ssm"
	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	stsapi "github.com/kylecannon/gostack/internal/api/sts"
	"github.com/kylecannon/gostack/internal/protocol/model"
)

// models are the client models of the services gostack generates, by
// botocore's name for them.
var models = map[string]string{
	"stepfunctions":   sfnapi.Model,
	"dynamodb":        dynamodbapi.Model,
	"dynamodbstreams": dynamodbstreamsapi.Model,
	"iam":             iamapi.Model,
	"kms":             kmsapi.Model,
	"lambda":          lambdaapi.Model,
	"logs":            logsapi.Model,
	"s3":              s3api.Model,
	"secretsmanager":  secretsmanagerapi.Model,
	"ses":             sesapi.Model,
	"sns":             snsapi.Model,
	"sqs":             sqsapi.Model,
	"ssm":             ssmapi.Model,
	"sts":             stsapi.Model,
}

// Service is the parsed model of one service.
type Service struct {
	*model.Service

	name string
}

var (
	parsedMu sync.Mutex
	parsed   = map[string]*Service{}
)

// Lookup is the model of the service botocore calls name, parsed on first
// use; nil when gostack generates no such service.
func Lookup(name string) *Service {
	parsedMu.Lock()
	defer parsedMu.Unlock()

	if s, ok := parsed[name]; ok {
		return s
	}

	raw, ok := models[name]
	if !ok {
		return nil
	}

	m, err := model.Parse(raw)
	if err != nil {
		// A generated model always parses; the tests read every one.
		panic(err)
	}

	s := &Service{Service: m, name: name}
	parsed[name] = s

	return s
}

// Name is botocore's name of the service.
func (s *Service) Name() string { return s.name }

// Exception is the name of the exception shape whose code is code: the class
// of the error botocore raises, "" for its plain ClientError.
func (s *Service) Exception(code string) string {
	for name, sh := range s.Shapes {
		if !sh.Exception {
			continue
		}

		c := sh.ErrorCode
		if c == "" {
			c = name
		}

		if c == code {
			return name
		}
	}

	return ""
}

// UUID version and variant bits.
const (
	uuidVersionKeep = 0x0f
	uuidVersion4    = 0x40
	uuidVariantKeep = 0x3f
	uuidVariant     = 0x80
)

// newToken is a random version 4 UUID, as botocore's generate_idempotent_uuid
// makes one.
func newToken() string {
	var b [16]byte

	// crypto/rand.Read never returns an error.
	_, _ = crand.Read(b[:])

	b[6] = b[6]&uuidVersionKeep | uuidVersion4
	b[8] = b[8]&uuidVariantKeep | uuidVariant

	return hex.EncodeToString(b[0:4]) + "-" + hex.EncodeToString(b[4:6]) + "-" + hex.EncodeToString(b[6:8]) + "-" +
		hex.EncodeToString(b[8:10]) + "-" + hex.EncodeToString(b[10:16])
}
