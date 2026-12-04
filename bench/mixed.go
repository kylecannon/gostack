package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sqs"
)

// This file is the mixed workload: the services an application uses together,
// loaded on one target at once. Three workers in four carry steady traffic and
// the fourth churns resources the way an agent does, creating them, using them
// once and deleting them.
//
//	mixed/traffic  a steady worker's cycle is PutObject and GetObject of its key
//	               (1 KiB), PutItem and GetItem of its item (100 B), Encrypt of
//	               32 B, GetParameter (256 B), GetSecretValue (256 B), then
//	               SendMessage to its queue and Publish to its topic, which
//	               delivers to that queue raw, ReceiveMessage until both
//	               messages are taken, and DeleteMessageBatch of them. A churn
//	               worker's cycle makes a queue, a topic subscribed to it, a
//	               bucket, a table and a parameter (churn-create), publishes one
//	               message and takes its delivery, puts and gets an object and an
//	               item and reads the parameter (churn-use), and deletes all of
//	               it (churn-delete).
//
// It speaks each service as that service's own workload does: S3 path style,
// DynamoDB json 1.0, KMS, Secrets Manager and SSM json 1.1, SNS as a form post,
// SQS through the SDK. Everything a steady worker reads, and the queue and topic
// it sends to, is made before the clock starts, which also loads every provider
// a target starts lazily. The run deletes all of it when the clock stops, with
// what a failed churn cycle made and could not delete, and fails when it cannot,
// so a soak (soak.go), which runs the cell again and again on one container,
// holds no more state at its end than at its start, save one KMS key pending
// deletion a run: what it gains is the target's. A failed steady cycle's
// messages are drained before that worker's next cycle, so no receive takes
// messages an earlier cycle left.
//
// The cells run at concurrency 16 and 64, persistence off. A cell at 1 has no
// room for both kinds of worker. Each service has its own PERSIST_* variable
// and a cell sets one, so a persistence-on cell would persist one service of the
// seven; the services' own cells measure that.

const (
	serviceMixed  = "mixed"
	workloadMixed = "traffic"

	opMixedS3Put       = "s3-put"
	opMixedS3Get       = "s3-get"
	opMixedDDBPut      = "dynamodb-put"
	opMixedDDBGet      = "dynamodb-get"
	opMixedEncrypt     = "kms-encrypt"
	opMixedParameter   = "ssm-get"
	opMixedSecret      = "secret-get"
	opMixedSend        = "sqs-send"
	opMixedPublish     = "sns-publish"
	opMixedReceive     = "sqs-receive"
	opMixedDelete      = "sqs-delete"
	opMixedChurnCreate = "churn-create"
	opMixedChurnUse    = "churn-use"
	opMixedChurnDelete = "churn-delete"

	// mixedChurnEvery is the share of churn workers: worker i churns when
	// i%mixedChurnEvery is the last of the group, so 16 workers hold 4 and 64 hold 16.
	mixedChurnEvery = 4

	mixedObjectBytes = 1 * bytesPerKiB
	mixedItemBytes   = ddbPayloadSmall
	mixedKMSBytes    = kmsPayloadSmall
	mixedValueBytes  = 256

	// mixedMessages is what a steady cycle puts on its queue: one SendMessage and
	// one delivery of a Publish.
	mixedMessages = 2

	// mixedSeedTime bounds the fixtures a cell makes before the clock: at 64
	// workers, 64 queues, topics and subscriptions, which LocalStack makes one at a
	// time, and the teardown after it.
	mixedSeedTime = 3 * time.Minute

	counterTakeRounds = "receive_rounds"

	// drainWait is WaitTimeSeconds of a drain's receive, the most SQS takes, and
	// drainEmpty the empty receives in a row a drain takes before it gives up.
	drainWait  = 20
	drainEmpty = 2

	// kmsShortestWindow is the fewest days ScheduleKeyDeletion takes.
	kmsShortestWindow = 7
)

var errMixed = errors.New("mixed")

// mixedWorkload is steady traffic across seven services, and resource churn,
// on one target at once.
type mixedWorkload struct{}

func (mixedWorkload) Service() string { return serviceMixed }
func (mixedWorkload) Name() string    { return workloadMixed }

func (mixedWorkload) Ops() []string {
	return []string{
		opMixedS3Put, opMixedS3Get, opMixedDDBPut, opMixedDDBGet, opMixedEncrypt, opMixedParameter, opMixedSecret,
		opMixedSend, opMixedPublish, opMixedReceive, opMixedDelete,
		opMixedChurnCreate, opMixedChurnUse, opMixedChurnDelete,
	}
}

// SeedTime is the fixtures made before the clock and deleted after it.
func (mixedWorkload) SeedTime(cellSpec) time.Duration { return mixedSeedTime }

func mixedCell(concurrency int) cellSpec {
	return cellSpec{Service: serviceMixed, Workload: workloadMixed, Concurrency: concurrency}
}

// Cells is concurrency 16 and 64 in the full and soak profiles, and 16 in the
// quick one.
func (mixedWorkload) Cells(profile string) []cellSpec {
	if profile == profileQuick {
		return []cellSpec{mixedCell(levelMid)}
	}

	return []cellSpec{mixedCell(levelMid), mixedCell(levelHigh)}
}

func (mixedWorkload) Run(ctx context.Context, c client, cell cellSpec, duration time.Duration) (runResult, error) {
	if cell.Concurrency < mixedChurnEvery {
		return runResult{}, fmt.Errorf("%w: concurrency %d must be at least %d, one churn worker in %d",
			errBadAxis, cell.Concurrency, mixedChurnEvery, mixedChurnEvery)
	}

	m := newMixed(c.endpoint, cell.Concurrency)

	err := m.setUp(ctx)
	if err != nil {
		return runResult{}, errors.Join(err, m.tearDown(context.WithoutCancel(ctx)))
	}

	l := loop{workers: cell.Concurrency, duration: duration, ops: mixedWorkload{}.Ops()}
	res, err := l.run(ctx, m.cycle)
	res.Counters = map[string]int{counterEmptyReceives: int(m.empty.Load()), counterTakeRounds: int(m.rounds.Load())}

	torn := m.tearDown(context.WithoutCancel(ctx))
	if err != nil {
		return res, err
	}

	if torn != nil {
		return res, fmt.Errorf("delete what the cell made: %w", torn)
	}

	return res, nil
}

// soakCell is the cell a soak runs: concurrency 16.
func (mixedWorkload) soakCell() cellSpec { return mixedCell(levelMid) }

// mixed is what the workers of one cell share: a client of each service and
// the fixtures the steady workers read and write.
type mixed struct {
	s3   s3Client
	ddb  ddbClient
	kms  kmsClient
	sm   jsonClient
	ssm  jsonClient
	sns  snsClient
	sqs  sdkDriver
	name string // the prefix of everything the cell makes
	n    int

	bucket, table, key, parameter, secret string
	// queues and topics are each steady worker's, by worker; a churn worker's
	// entry is empty.
	queues, topics []string
	puts, gets     [][]byte
	// owed is, by steady worker, the messages a failed cycle put on its queue
	// and did not take off, which its next cycle drains before it starts.
	owed []int
	// left is, by churn worker, what its failed cycles made and could not
	// delete, for tearDown.
	left [][]churned

	object, value, plaintext []byte
	churns                   atomic.Int64
	empty, rounds            atomic.Int64
}

func newMixed(endpoint string, workers int) *mixed {
	queues := newSQSClient(endpoint, workers)

	return &mixed{
		s3:        newS3Client(endpoint, workers),
		ddb:       newDDBClient(endpoint, workers),
		kms:       newKMSClient(endpoint, workers),
		sm:        newSecretsClient(endpoint, workers),
		ssm:       newSSMClient(endpoint, workers),
		sns:       snsClient{http: &http.Client{Transport: newTransport(workers)}, endpoint: endpoint},
		sqs:       sdkDriver{client: queues},
		name:      fmt.Sprintf("bench-mixed-%x", time.Now().UnixNano()),
		n:         workers,
		owed:      make([]int, workers),
		left:      make([][]churned, workers),
		object:    []byte(payloadBody(mixedObjectBytes)),
		value:     []byte(payloadBody(mixedValueBytes)),
		plaintext: []byte(payloadBody(mixedKMSBytes)),
	}
}

// churns reports whether worker churns resources rather than carrying traffic.
func churns(worker int) bool { return worker%mixedChurnEvery == mixedChurnEvery-1 }

// setUp makes the shared fixtures and each steady worker's queue and topic. What
// it made is recorded as it goes, so tearDown deletes it after a failure too.
func (m *mixed) setUp(ctx context.Context) error {
	m.bucket = "/" + m.name

	err := m.s3.call(ctx, http.MethodPut, m.bucket, nil)
	if err != nil {
		m.bucket = ""

		return fmt.Errorf("create bucket: %w", err)
	}

	err = m.ddb.createNamedTable(ctx, m.name)
	if err != nil {
		return err
	}

	m.table = m.name

	m.key, err = m.kms.createKey(ctx, "SYMMETRIC_DEFAULT", "ENCRYPT_DECRYPT")
	if err != nil {
		return err
	}

	err = m.ssm.putParameter(ctx, "/"+m.name, string(m.value))
	if err != nil {
		return err
	}

	m.parameter = "/" + m.name

	tok := newTokens()

	err = m.sm.createSecret(ctx, string(m.value), tok)
	if err != nil {
		return err
	}

	m.secret = tok.secretID()

	return m.setUpWorkers(ctx)
}

// setUpWorkers makes each steady worker's queue, its topic and the raw
// subscription between them, and the requests of its item.
func (m *mixed) setUpWorkers(ctx context.Context) error {
	m.queues, m.topics = make([]string, m.n), make([]string, m.n)
	m.puts, m.gets = make([][]byte, m.n), make([][]byte, m.n)

	for i := range m.n {
		if churns(i) {
			continue
		}

		var err error

		m.puts[i], err = putBody(m.table, workerKey(i), "item", mixedItemBytes)
		if err != nil {
			return err
		}

		m.gets[i], err = json.Marshal(map[string]any{ddbTableName: m.table, ddbKeyMember: ddbKey(workerKey(i), "item")})
		if err != nil {
			return fmt.Errorf("encode GetItem: %w", err)
		}

		m.queues[i], m.topics[i], err = m.pipe(ctx, m.name+"-w"+strconv.Itoa(i))
		if err != nil {
			return err
		}
	}

	return nil
}

// pipe makes a queue and a topic of name that delivers to it raw, and returns
// the queue's URL and the topic's ARN. A queue it made is returned with an error
// that came after it, so the caller can delete it.
func (m *mixed) pipe(ctx context.Context, name string) (queueURL, topicARN string, err error) {
	queueURL, arn, err := createQueue(ctx, m.sqs.client, name, nil)
	if err != nil {
		return queueURL, "", err
	}

	body, err := m.sns.call(ctx, "CreateTopic", "&Name="+name)
	if err != nil {
		return queueURL, "", err
	}

	topicARN = between(body, "<TopicArn>", "</TopicArn>")
	if topicARN == "" {
		return queueURL, "", fmt.Errorf("%w: CreateTopic answered no TopicArn: %.*s", errMixed, formErrorHead, body)
	}

	_, err = m.sns.call(ctx, "Subscribe", "&TopicArn="+url.QueryEscape(topicARN)+"&Protocol=sqs&Endpoint="+
		url.QueryEscape(arn)+"&Attributes.entry.1.key=RawMessageDelivery&Attributes.entry.1.value=true")
	if err != nil {
		return queueURL, topicARN, err
	}

	return queueURL, topicARN, nil
}

// tearDown deletes everything setUp made, and what failed churn cycles left,
// trying every deletion.
func (m *mixed) tearDown(ctx context.Context) error {
	var errs []error

	for _, left := range m.left {
		for i := range left {
			errs = append(errs, m.churnDelete(ctx, &left[i]))
		}
	}

	for i := range m.queues {
		errs = append(errs, m.unpipe(ctx, m.queues[i], m.topics[i]))
	}

	if m.bucket != "" {
		for i := range m.n {
			if !churns(i) {
				errs = append(errs, m.s3.call(ctx, http.MethodDelete, m.bucket+"/"+workerKey(i), nil))
			}
		}

		errs = append(errs, m.s3.call(ctx, http.MethodDelete, m.bucket, nil))
	}

	if m.table != "" {
		errs = append(errs, m.ddb.call(ctx, "DeleteTable", map[string]string{ddbTableName: m.table}, nil))
	}

	if m.key != "" {
		errs = append(errs, m.kms.call(ctx, "ScheduleKeyDeletion",
			map[string]any{kmsKeyID: m.key, "PendingWindowInDays": kmsShortestWindow}, nil))
	}

	if m.parameter != "" {
		errs = append(errs, m.ssm.call(ctx, "DeleteParameter", map[string]string{fieldName: m.parameter}, nil))
	}

	if m.secret != "" {
		errs = append(errs, m.sm.call(ctx, "DeleteSecret",
			map[string]any{fieldSecretID: m.secret, "ForceDeleteWithoutRecovery": true}, nil))
	}

	return errors.Join(errs...)
}

// unpipe deletes a topic and a queue pipe made; an empty one was not made.
func (m *mixed) unpipe(ctx context.Context, queueURL, topicARN string) error {
	var errs []error

	if topicARN != "" {
		errs = append(errs, m.deleteTopic(ctx, topicARN))
	}

	if queueURL != "" {
		errs = append(errs, m.deleteQueue(ctx, queueURL))
	}

	return errors.Join(errs...)
}

func (m *mixed) deleteTopic(ctx context.Context, topicARN string) error {
	_, err := m.sns.call(ctx, "DeleteTopic", "&TopicArn="+url.QueryEscape(topicARN))

	return err
}

func (m *mixed) deleteQueue(ctx context.Context, queueURL string) error {
	_, err := m.sqs.client.DeleteQueue(ctx, &sqs.DeleteQueueInput{QueueUrl: &queueURL})
	if err != nil {
		return fmt.Errorf("delete queue: %w", err)
	}

	return nil
}

// cycle is a steady cycle or a churn cycle, by worker.
func (m *mixed) cycle(ctx context.Context, worker int, rec *recorder) {
	if churns(worker) {
		m.churn(ctx, worker, rec)

		return
	}

	m.steady(ctx, worker, rec)
}

// steady is one cycle of a steady worker. A failed call ends the cycle, and the
// messages it left on the queue are drained before the next one starts, so that
// cycle's receive waits for its own.
func (m *mixed) steady(ctx context.Context, worker int, rec *recorder) {
	object := m.bucket + "/" + workerKey(worker)
	queue := m.queues[worker]

	if m.owed[worker] > 0 {
		err := m.drain(ctx, worker)
		if err != nil {
			rec.fail(opMixedReceive, err)

			return
		}
	}

	ok := rec.measure(opMixedS3Put, func() error { return m.s3.call(ctx, http.MethodPut, object, m.object) }) &&
		rec.measure(opMixedS3Get, func() error { return m.s3.get(ctx, object, len(m.object)) }) &&
		rec.measure(opMixedDDBPut, func() error { return m.ddb.send(ctx, ddbTarget, "PutItem", m.puts[worker], nil) }) &&
		rec.measure(opMixedDDBGet, func() error { return m.getItem(ctx, m.gets[worker]) }) &&
		rec.measure(opMixedEncrypt, func() error {
			_, sealErr := m.kms.encrypt(ctx, m.key, m.plaintext)

			return sealErr
		}) &&
		rec.measure(opMixedParameter, func() error { return m.ssm.getParameter(ctx, m.parameter, len(m.value)) }) &&
		rec.measure(opMixedSecret, func() error { return m.sm.getSecretValue(ctx, m.secret, len(m.value)) }) &&
		rec.measure(opMixedSend, func() error {
			return m.owe(worker, m.sqs.send(ctx, queue, []message{{body: string(m.value)}}))
		}) &&
		rec.measure(opMixedPublish, func() error {
			_, publishErr := m.sns.call(ctx, "Publish", "&TopicArn="+url.QueryEscape(m.topics[worker])+
				"&Message="+url.QueryEscape(string(m.value)))

			return m.owe(worker, publishErr)
		})
	if !ok {
		return
	}

	var handles []string

	if !rec.measure(opMixedReceive, func() error {
		var takeErr error
		handles, takeErr = m.take(ctx, queue, mixedMessages)

		return takeErr
	}) {
		// What it took before it failed is deleted untimed; the rest is drained.
		if len(handles) > 0 && m.sqs.remove(context.WithoutCancel(ctx), queue, handles) == nil {
			m.paid(worker, len(handles))
		}

		return
	}

	if rec.measure(opMixedDelete, func() error { return m.sqs.remove(ctx, queue, handles) }) {
		m.paid(worker, len(handles))
		rec.cycles++
	}
}

// owe counts a message a steady worker put on its queue, when err says it did.
func (m *mixed) owe(worker int, err error) error {
	if err == nil {
		m.owed[worker]++
	}

	return err
}

// paid counts n messages a steady worker took off its queue and deleted.
func (m *mixed) paid(worker, n int) { m.owed[worker] = max(0, m.owed[worker]-n) }

// drain takes off a steady worker's queue, untimed, the messages a failed cycle
// left there. A message whose delete failed is in flight until its visibility
// timeout ends (30 s by default), which drainEmpty receives of drainWait
// outlast. Messages that do not come back by then are lost, and an error; the
// worker owes none after it.
func (m *mixed) drain(ctx context.Context, worker int) error {
	queue := m.queues[worker]

	for empty := 0; m.owed[worker] > 0; {
		got, err := m.sqs.receive(ctx, queue, min(m.owed[worker], batchSize), drainWait)
		if err != nil {
			return fmt.Errorf("drain: %w", err)
		}

		if len(got) == 0 {
			empty++
			if empty >= drainEmpty {
				lost := m.owed[worker]
				m.owed[worker] = 0

				return fmt.Errorf("%w: drain: %d messages a failed cycle left on %s did not come back in %d "+
					"receives of %d s", errMixed, lost, queue, empty, drainWait)
			}

			continue
		}

		empty = 0

		err = m.sqs.remove(ctx, queue, got)
		if err != nil {
			return fmt.Errorf("drain: %w", err)
		}

		m.paid(worker, len(got))
	}

	return nil
}

// getItem reads a steady worker's item and checks its size.
func (m *mixed) getItem(ctx context.Context, request []byte) error {
	var out struct{ Item map[string]ddbS }

	err := m.ddb.send(ctx, ddbTarget, "GetItem", request, &out)
	if err != nil {
		return err
	}

	if got := len(out.Item["v"].S); got != mixedItemBytes {
		return fmt.Errorf("%w: GetItem answered a %d-byte v, not the %d put", errMixed, got, mixedItemBytes)
	}

	return nil
}

// take receives from queue until it holds want messages, waiting for a delivery,
// and returns their receipt handles. An empty receive counts in m.empty, and
// gives up after snsMaxEmpty of them. With an error it returns the handles it
// took before it, for the caller to delete.
func (m *mixed) take(ctx context.Context, queue string, want int) ([]string, error) {
	var (
		handles []string
		empty   int
	)

	for len(handles) < want {
		m.rounds.Add(1)

		got, err := m.sqs.receive(ctx, queue, want-len(handles), snsReceiveWait)
		if err != nil {
			return handles, err
		}

		if len(got) == 0 {
			m.empty.Add(1)

			empty++
			if empty >= snsMaxEmpty {
				return handles, fmt.Errorf("%w: took %d of %d messages off %s in %d empty receives of %d s", errMixed,
					len(handles), want, queue, empty, snsReceiveWait)
			}
		}

		handles = append(handles, got...)
	}

	return handles, nil
}

// churned is what one churn cycle made. A resource's field is set once the
// target answered its create and cleared once it answered its delete, so a
// failed cycle deletes what it made and nothing else.
type churned struct {
	name, queue, topic, bucket, table, parameter string
}

func (c churned) made() bool {
	return c.queue != "" || c.topic != "" || c.bucket != "" || c.table != "" || c.parameter != ""
}

// churnObject is the key of the object a churn cycle puts in its bucket.
const churnObject = "object"

// churn is one cycle of a churn worker: make, use once, delete. A failed cycle
// deletes what it made, untimed, and leaves what the target would not delete to
// tearDown, which fails the run when it cannot delete it either: a soak's
// memory is the target's own only while nothing the cell made outlives it.
func (m *mixed) churn(ctx context.Context, worker int, rec *recorder) {
	c := churned{name: m.name + "-c" + strconv.Itoa(worker) + "-" + strconv.FormatInt(m.churns.Add(1), 10)}

	if rec.measure(opMixedChurnCreate, func() error { return m.churnCreate(ctx, &c) }) &&
		rec.measure(opMixedChurnUse, func() error { return m.churnUse(ctx, c) }) &&
		rec.measure(opMixedChurnDelete, func() error { return m.churnDelete(ctx, &c) }) {
		rec.cycles++

		return
	}

	if c.made() && m.churnDelete(context.WithoutCancel(ctx), &c) != nil {
		m.left[worker] = append(m.left[worker], c)
	}
}

func (m *mixed) churnCreate(ctx context.Context, c *churned) error {
	var err error

	c.queue, c.topic, err = m.pipe(ctx, c.name)
	if err != nil {
		return err
	}

	err = m.s3.call(ctx, http.MethodPut, "/"+c.name, nil)
	if err != nil {
		return fmt.Errorf("create bucket: %w", err)
	}

	c.bucket = "/" + c.name

	err = m.ddb.createNamedTable(ctx, c.name)
	if err != nil {
		return err
	}

	c.table = c.name

	err = m.ssm.putParameter(ctx, "/"+c.name, string(m.value))
	if err != nil {
		return err
	}

	c.parameter = "/" + c.name

	return nil
}

func (m *mixed) churnUse(ctx context.Context, c churned) error {
	_, err := m.sns.call(ctx, "Publish", "&TopicArn="+url.QueryEscape(c.topic)+"&Message="+
		url.QueryEscape(string(m.value)))
	if err != nil {
		return err
	}

	handles, err := m.take(ctx, c.queue, 1)
	if err != nil {
		return err
	}

	err = m.sqs.remove(ctx, c.queue, handles)
	if err != nil {
		return err
	}

	object := c.bucket + "/" + churnObject

	err = m.s3.call(ctx, http.MethodPut, object, m.object)
	if err != nil {
		return err
	}

	err = m.s3.get(ctx, object, len(m.object))
	if err != nil {
		return err
	}

	put, err := putBody(c.table, "churn", "item", mixedItemBytes)
	if err != nil {
		return err
	}

	err = m.ddb.send(ctx, ddbTarget, "PutItem", put, nil)
	if err != nil {
		return err
	}

	get, err := json.Marshal(map[string]any{ddbTableName: c.table, ddbKeyMember: ddbKey("churn", "item")})
	if err != nil {
		return fmt.Errorf("encode GetItem: %w", err)
	}

	err = m.getItem(ctx, get)
	if err != nil {
		return err
	}

	return m.ssm.getParameter(ctx, c.parameter, len(m.value))
}

// churnDelete deletes what c holds, trying every deletion, and clears each one
// the target deleted.
func (m *mixed) churnDelete(ctx context.Context, c *churned) error {
	var errs []error

	deleted := func(field *string, err error) {
		if err == nil {
			*field = ""
		}

		errs = append(errs, err)
	}

	if c.bucket != "" {
		err := m.s3.call(ctx, http.MethodDelete, c.bucket+"/"+churnObject, nil)
		if err == nil {
			err = m.s3.call(ctx, http.MethodDelete, c.bucket, nil)
		}

		deleted(&c.bucket, err)
	}

	if c.table != "" {
		deleted(&c.table, m.ddb.call(ctx, "DeleteTable", map[string]string{ddbTableName: c.table}, nil))
	}

	if c.parameter != "" {
		deleted(&c.parameter, m.ssm.call(ctx, "DeleteParameter", map[string]string{fieldName: c.parameter}, nil))
	}

	if c.topic != "" {
		deleted(&c.topic, m.deleteTopic(ctx, c.topic))
	}

	if c.queue != "" {
		deleted(&c.queue, m.deleteQueue(ctx, c.queue))
	}

	return errors.Join(errs...)
}
