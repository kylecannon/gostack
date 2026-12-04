package iam_test

import (
	"fmt"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/service/iam"
	"github.com/stretchr/testify/require"
)

// BenchmarkCreateUserAccessKey makes a user and then its access key, the two
// calls test_get_caller_identity_user_access_key starts with, on every
// iteration, through the real gateway handler, with persistence off and then
// on. One iteration is two calls on each worker. A user takes no document and
// its key no input, so concurrency and persistence are the only axes.
func BenchmarkCreateUserAccessKey(b *testing.B) {
	for _, persisted := range []bool{false, true} {
		for _, workers := range benchConcurrency {
			name := fmt.Sprintf("concurrency=%d", workers)
			if persisted {
				name = "persist=on/" + name
			}

			b.Run(name, func(b *testing.B) {
				p := iam.New(nil)

				var eng gateway.Dirtier
				if persisted {
					eng = benchEngine(b, p)
				}

				h := handlerFor(b, p, eng)

				sinks := make([]*sink, workers)
				for worker := range workers {
					sinks[worker] = newSink()
				}

				var next atomic.Int64

				b.ReportAllocs()

				for b.Loop() {
					err := fanOut(workers, func(worker int) error {
						user := url.Values{userParam: {"user-" + strconv.FormatInt(next.Add(1), 10)}}

						err := send(h, sinks[worker], "CreateUser", form("CreateUser", user))
						if err != nil {
							return err
						}

						return send(h, sinks[worker], "CreateAccessKey", form("CreateAccessKey", user))
					})
					require.NoError(b, err)
				}
			})
		}
	}
}
