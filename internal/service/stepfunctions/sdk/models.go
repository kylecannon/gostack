// Package sdk makes the calls of Step Functions' service integrations as
// LocalStack makes them with boto3: it reads the parameters as LocalStack's
// StateTaskService normalises them, has internal/protocol/client build the
// request and parse the answer, and writes the answer's values as
// LocalStack's to_json_str does, with the members cased as Step Functions
// cases them.
package sdk

import (
	"sync"

	"github.com/kylecannon/gostack/internal/protocol/client"
	"github.com/kylecannon/gostack/internal/protocol/model"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
)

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

// Service is the client of one service, with its operations by the snake
// case of their names.
type Service struct {
	*client.Service

	snake map[string]*model.Operation
}

var (
	servicesMu sync.Mutex
	services   = map[string]*Service{}
)

// Lookup is the service botocore calls name; nil when gostack generates no
// such service.
func Lookup(name string) *Service {
	servicesMu.Lock()
	defer servicesMu.Unlock()

	if s, ok := services[name]; ok {
		return s
	}

	c := client.Lookup(name)
	if c == nil {
		return nil
	}

	s := &Service{Service: c, snake: make(map[string]*model.Operation, len(c.Operations))}
	for _, op := range c.Operations {
		s.snake[asl.SnakeCase(op.Name)] = op
	}

	services[name] = s

	return s
}

// Operation is the operation whose name has the snake case of action's, as
// boto3 finds a client method; nil when there is none.
func (s *Service) Operation(action string) *model.Operation {
	return s.snake[asl.SnakeCase(action)]
}
