// Package sdk makes the calls of Step Functions' service integrations as
// LocalStack makes them with boto3: it reads the parameters as LocalStack's
// StateTaskService normalises them, builds the request of any protocol a
// generated service speaks from that service's model, and reads the answer
// back as botocore parses it, with the members cased as Step Functions cases
// them. The call itself goes through internal/inproc.
package sdk

import (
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
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
)

// models are the models of the services gostack generates, by botocore's
// name for them.
var models = map[string]string{
	stepfunctions:     sfnapi.Model,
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

// botoNames are Step Functions' names of services whose botocore name
// differs (LocalStack's _SERVICE_NAME_SFN_TO_BOTO_OVERRIDES).
var botoNames = map[string]string{"sfn": stepfunctions, "states": stepfunctions}

// stepfunctions is botocore's name of Step Functions.
const stepfunctions = "stepfunctions"

// BotoName is botocore's name of the service Step Functions calls service.
func BotoName(service string) string {
	if n, ok := botoNames[service]; ok {
		return n
	}

	return service
}

// Service is the parsed model of one service, with its operations by the
// snake case of their names.
type Service struct {
	*model.Service

	name  string
	snake map[string]*model.Operation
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

	s := &Service{Service: m, name: name, snake: make(map[string]*model.Operation, len(m.Operations))}
	for _, op := range m.Operations {
		s.snake[asl.SnakeCase(op.Name)] = op
	}

	parsed[name] = s

	return s
}

// Name is botocore's name of the service.
func (s *Service) Name() string { return s.name }

// Operation is the operation whose name has the snake case of action's, as
// boto3 finds a client method; nil when there is none.
func (s *Service) Operation(action string) *model.Operation {
	return s.snake[asl.SnakeCase(action)]
}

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
