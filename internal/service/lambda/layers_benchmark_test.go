package lambda_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/require"
)

// BenchmarkPublishLayerVersion publishes a version of each caller's own
// layer in each iteration, across the payload axis, with persistence off and
// then on: the decode of the package, its write to the store and the version
// put in place.
func BenchmarkPublishLayerVersion(b *testing.B) {
	for _, persisted := range []bool{false, true} {
		for _, payload := range benchPayloads {
			for _, workers := range benchConcurrency {
				if payload.size*workers > benchBudget {
					continue
				}

				name := cellName(persisted, fmt.Sprintf("payload=%s/concurrency=%d", payload.name, workers))
				b.Run(name, func(b *testing.B) { benchPublishLayer(b, persisted, payload.size, workers) })
			}
		}
	}
}

func benchPublishLayer(b *testing.B, persisted bool, size, workers int) {
	l := newBenchLambda(b, persisted)
	code := benchZip(b, size)
	body, err := json.Marshal(obj{"Content": obj{fieldZipFile: code}, "CompatibleRuntimes": []string{runtimePython}})
	require.NoError(b, err)

	sinks := make([]*sink, workers)
	for worker := range workers {
		sinks[worker] = newSink()
	}

	kept := 0

	b.SetBytes(int64(len(code) * workers))
	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(workers, func(worker int) error {
			return l.send(sinks[worker], http.MethodPost, layersPath+"/"+workerName(worker)+"/versions", body,
				http.StatusCreated)
		})
		require.NoError(b, err)

		if kept += len(code) * workers; kept > benchKeep {
			b.StopTimer()
			l.p.Reset("", "")
			kept = 0
			b.StartTimer()
		}
	}
}

// BenchmarkColdStartLayers starts a new container for each invocation, of a
// function that names 0, 1 and 5 layers of 1 KiB each, whose containers are
// the in-process fake of lambda-runtime-init: the cost the layers add is
// their unpacking into /opt.
func BenchmarkColdStartLayers(b *testing.B) {
	for _, count := range []int{0, 1, 5} {
		b.Run(fmt.Sprintf("layers=%d", count), func(b *testing.B) { benchColdStartLayers(b, count) })
	}
}

func benchColdStartLayers(b *testing.B, count int) {
	fake := newFakeEngine()
	_, c := newInvoker(b, fake, time.Hour)

	arns := make([]string, 0, count)

	for i := range count {
		published := c.publishLayer(fmt.Sprintf("layer-%d", i), benchZip(b, 1<<10))
		arn, _ := published["LayerVersionArn"].(string)
		arns = append(arns, arn)
	}

	c.create("bench", zipOf(b, "x"), obj{fieldLayers: arns})
	c.active("bench")

	b.ReportAllocs()

	for b.Loop() {
		got := c.invoke("bench", `{}`)
		if got.status != http.StatusOK {
			b.Fatalf("invoke answered %d: %s", got.status, got.body)
		}

		// Retiring the function's containers makes the next invocation start one.
		b.StopTimer()
		lambda.RemoveIdle(c.p)
		b.StartTimer()
	}
}
