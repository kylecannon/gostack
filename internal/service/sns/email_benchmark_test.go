package sns_test

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/sns"
)

// BenchmarkPublishEmail times one Publish through the real gateway and its
// deliveries to every email or email-json subscriber: three SES query calls
// each, VerifyEmailAddress of the endpoint and of the sender, then SendEmail.
// The clock stops when the last call is answered. The calls go to a handler
// that reads and discards them, as BenchmarkPublish's SendMessage calls do, so
// SES's own cost, which its benchmarks cover, stays out. A standard publish
// changes nothing SNS saves, so there is no persistence row.
//
//	BenchmarkPublishEmail/subscribers=10/protocol=email-json/delivery=envelope/payload=16KiB
//	BenchmarkPublishEmail/subscribers=1/protocol=email/payload=256B
func BenchmarkPublishEmail(b *testing.B) {
	for _, c := range emailCells() {
		b.Run(c.name(), func(b *testing.B) { benchPublishEmail(b, c) })
	}
}

const (
	protocolEmail     = "email"
	protocolEmailJSON = "email-json"
)

// emailCell is a point on the email publish's axes.
type emailCell struct {
	subscribers int
	protocol    string
	raw         bool
	payload     int
	size        string
}

// name leaves the delivery axis out of an email cell, which always gets the
// message as published.
func (c emailCell) name() string {
	delivery := ""

	switch {
	case c.protocol == protocolEmail:
	case c.raw:
		delivery = "/delivery=" + deliveryRaw
	default:
		delivery = "/delivery=envelope"
	}

	return fmt.Sprintf("subscribers=%d/protocol=%s%s/payload=%s", c.subscribers, c.protocol, delivery, c.size)
}

// emailCells crosses one and ten subscribers, both protocols and the three
// publish payloads, and email-json with raw delivery, which sends the message
// as email does. The largest payload runs at one subscriber, as the queue rows
// run it at the narrower fan-outs only.
func emailCells() []emailCell {
	var cells []emailCell

	for _, subscribers := range []int{1, 10} {
		for i, payload := range publishPayloads {
			if subscribers > 1 && i == len(publishPayloads)-1 {
				continue
			}

			base := emailCell{subscribers: subscribers, payload: payload.size, size: payload.name}

			for _, c := range []emailCell{
				{protocol: protocolEmail}, {protocol: protocolEmailJSON}, {protocol: protocolEmailJSON, raw: true},
			} {
				c.subscribers, c.payload, c.size = base.subscribers, base.payload, base.size
				cells = append(cells, c)
			}
		}
	}

	return cells
}

func benchPublishEmail(b *testing.B, c emailCell) {
	provider := sns.New(nil, nil)
	b.Cleanup(func() { provider.Close(b.Context()) })

	g, err := gateway.New(func() gateway.Settings { return gateway.Settings{Listen: []string{listenAny}} },
		[]service.Registration{provider.Registration()}, nil, nil)
	if err != nil {
		b.Fatal(err)
	}

	provider.Bind(http.HandlerFunc(discardSQS))

	gw := &benchGateway{b: b, handler: g.Handler(), provider: provider}
	gw.must(queryForm("CreateTopic", paramName, benchPublishTopic).Encode())

	topic := arnPrefix + benchPublishTopic

	for i := range c.subscribers {
		params := []string{
			paramTopicArn, topic, paramProtocol, c.protocol, paramEndpoint, "bench-" + strconv.Itoa(i) + "@example.com",
		}
		if c.raw {
			params = append(params, "Attributes.entry.1.key", attrRaw, "Attributes.entry.1.value", textTrue)
		}

		gw.must(queryForm(opSubscribe, params...).Encode())
	}

	// One publish before the clock starts, and the signing key made, so
	// neither is timed.
	gw.must(queryForm(opPublish, paramTopicArn, topic, paramMessage, "warm").Encode())
	provider.AwaitDeliveries(b.Context())
	awaitSigningKey(b, provider)

	form := queryForm(opPublish, paramTopicArn, topic, paramMessage, strings.Repeat("m", c.payload)).Encode() +
		benchAttrs

	b.SetBytes(int64(c.payload))
	b.ReportAllocs()

	for b.Loop() {
		gw.must(form)
		provider.AwaitDeliveries(b.Context())
	}

	if dropped := provider.Dropped(); dropped != 0 {
		b.Fatalf("%d deliveries dropped", dropped)
	}
}
