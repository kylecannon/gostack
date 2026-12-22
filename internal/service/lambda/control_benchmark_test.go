package lambda_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/require"
)

// The benchmark matrix of the function URL, layer, provisioned concurrency,
// code signing and function setting operations (docs/standards.md,
// "Benchmarks"), each through the real gateway handler, each caller on its
// own function, layer and code signing config, for example
//
//	BenchmarkFunctionControl/persist=on/op=PutProvisionedConcurrencyConfig/concurrency=16
//
// The changes run with persistence off and then on; the reads never mark
// Lambda dirty and carry no persistence axis. An operation that cannot repeat
// runs with the one that undoes it, and the op names both. Provisioning
// reaches no container engine, so each provisioned config ends FAILED, off
// the timed path; the time is the control plane's. No cell is left out: the
// slowest, PublishLayerVersion+DeleteLayerVersion with persistence on at 16
// callers, took 2.6 ms on an M1 Max, a pre-check the gate's runners overrule
// (docs/standards.md).

// The paths of a caller's own resources.
const (
	cscFunctionPath = "/2020-06-30/functions/"
	recursionPath   = "/2024-08-31/functions/"
	runtimeMgmtPath = "/2021-07-20/functions/"
	accountPath     = "/2016-08-19/account-settings"
	benchStatement  = "bench"
	benchPublishers = `{"AllowedPublishers":{"SigningProfileVersionArns":` +
		`["arn:aws:signer:us-east-1:000000000000:/signing-profiles/p"]}}`
)

// ctlWorker is one caller of BenchmarkFunctionControl and what it made.
type ctlWorker struct {
	fn, layer string
	// csc is the caller's code signing config's ARN, escaped for a path, and
	// cscBody the PutFunctionCodeSigningConfig of it.
	csc     string
	cscBody []byte
	// made is what the last call that keeps its answer made: a code signing
	// config's escaped ARN, or a layer version.
	made string
	// layerBody publishes a version of the caller's layer.
	layerBody []byte
	sink      *sink
}

// ctlCall is one call of an operation. keep reads what the call made from
// its answer.
type ctlCall struct {
	method string
	path   func(w *ctlWorker) string
	body   func(w *ctlWorker) []byte
	want   int
	keep   func(w *ctlWorker, answer []byte) error
}

type ctlOp struct {
	name   string
	change bool
	calls  []ctlCall
}

func fixed(raw string) func(*ctlWorker) []byte { return func(*ctlWorker) []byte { return []byte(raw) } }

func urlOf(w *ctlWorker) string      { return urlPath + w.fn + "/url" }
func aliasURLOf(w *ctlWorker) string { return urlPath + w.fn + "/url?Qualifier=" + aliasLive }
func layerVersionsOf(w *ctlWorker) string {
	return layersPath + "/" + w.layer + "/versions"
}
func layerPolicyOf(w *ctlWorker) string { return layerVersionsOf(w) + "/1/policy" }
func provisionedOf(w *ctlWorker) string { return provisionedPathOf(w.fn, "1") }
func cscOf(w *ctlWorker) string         { return cscPath + "/" + w.csc }
func fnCSCOf(w *ctlWorker) string       { return cscFunctionPath + w.fn + "/code-signing-config" }

// cscARN is the ARN of a code signing config in an answer.
type cscARN struct {
	ARN string `json:"CodeSigningConfigArn"`
}

// keepCSC keeps the ARN of the code signing config an answer made.
func keepCSC(w *ctlWorker, answer []byte) error {
	var out struct {
		Config cscARN `json:"CodeSigningConfig"`
	}

	err := json.Unmarshal(answer, &out)
	if err != nil {
		return fmt.Errorf("decode the code signing config: %w", err)
	}

	w.made = url.PathEscape(out.Config.ARN)

	return nil
}

// keepVersion keeps the layer version an answer made.
func keepVersion(w *ctlWorker, answer []byte) error {
	var out struct {
		Version int `json:"Version"`
	}

	err := json.Unmarshal(answer, &out)
	if err != nil {
		return fmt.Errorf("decode the layer version: %w", err)
	}

	w.made = strconv.Itoa(out.Version)

	return nil
}

var ctlOps = []ctlOp{
	{"CreateFunctionUrlConfig+Delete", true, []ctlCall{
		{http.MethodPost, aliasURLOf, fixed(`{"AuthType":"NONE"}`), http.StatusCreated, nil},
		{http.MethodDelete, aliasURLOf, nil, http.StatusNoContent, nil},
	}},
	{"UpdateFunctionUrlConfig", true, []ctlCall{
		{http.MethodPut, urlOf, fixed(`{"AuthType":"NONE","Cors":{"AllowOrigins":["*"]}}`), http.StatusOK, nil},
	}},
	{"GetFunctionUrlConfig", false, []ctlCall{{http.MethodGet, urlOf, nil, http.StatusOK, nil}}},
	{"ListFunctionUrlConfigs", false, []ctlCall{{
		http.MethodGet, func(w *ctlWorker) string { return urlPath + w.fn + "/urls" }, nil, http.StatusOK, nil,
	}}},
	{"PublishLayerVersion+DeleteLayerVersion", true, []ctlCall{
		{
			http.MethodPost, layerVersionsOf, func(w *ctlWorker) []byte { return w.layerBody }, http.StatusCreated,
			keepVersion,
		},
		{
			http.MethodDelete, func(w *ctlWorker) string { return layerVersionsOf(w) + "/" + w.made }, nil,
			http.StatusNoContent, nil,
		},
	}},
	{"AddLayerVersionPermission+Remove", true, []ctlCall{
		{
			http.MethodPost, layerPolicyOf,
			fixed(`{"StatementId":"` + benchStatement + `","Action":"lambda:GetLayerVersion","Principal":"*"}`),
			http.StatusCreated, nil,
		},
		{
			http.MethodDelete, func(w *ctlWorker) string { return layerPolicyOf(w) + "/" + benchStatement }, nil,
			http.StatusNoContent, nil,
		},
	}},
	{"GetLayerVersion", false, []ctlCall{{
		http.MethodGet, func(w *ctlWorker) string { return layerVersionsOf(w) + "/1" }, nil, http.StatusOK, nil,
	}}},
	{"GetLayerVersionByArn", false, []ctlCall{{
		http.MethodGet, func(w *ctlWorker) string {
			return layersPath + "?find=LayerVersion&Arn=" + url.QueryEscape(layerPrefix+w.layer+":1")
		}, nil, http.StatusOK, nil,
	}}},
	{"ListLayers", false, []ctlCall{{
		http.MethodGet, func(*ctlWorker) string { return layersPath }, nil, http.StatusOK, nil,
	}}},
	{"ListLayerVersions", false, []ctlCall{{http.MethodGet, layerVersionsOf, nil, http.StatusOK, nil}}},
	{"GetLayerVersionPolicy", false, []ctlCall{{http.MethodGet, layerPolicyOf, nil, http.StatusOK, nil}}},
	{"PutProvisionedConcurrencyConfig", true, []ctlCall{
		{http.MethodPut, provisionedOf, fixed(`{"ProvisionedConcurrentExecutions":1}`), http.StatusAccepted, nil},
	}},
	{"PutProvisionedConcurrencyConfig+Delete", true, []ctlCall{
		{http.MethodPut, provisionedOf, fixed(`{"ProvisionedConcurrentExecutions":1}`), http.StatusAccepted, nil},
		{http.MethodDelete, provisionedOf, nil, http.StatusNoContent, nil},
	}},
	{"GetProvisionedConcurrencyConfig", false, []ctlCall{{http.MethodGet, provisionedOf, nil, http.StatusOK, nil}}},
	{"ListProvisionedConcurrencyConfigs", false, []ctlCall{{
		http.MethodGet, func(w *ctlWorker) string {
			return "/2019-09-30/functions/" + w.fn + "/provisioned-concurrency?List=ALL"
		}, nil, http.StatusOK, nil,
	}}},
	{"GetAccountSettings", false, []ctlCall{{
		http.MethodGet, func(*ctlWorker) string { return accountPath }, nil, http.StatusOK, nil,
	}}},
	{"CreateCodeSigningConfig+Delete", true, []ctlCall{
		{http.MethodPost, func(*ctlWorker) string { return cscPath }, fixed(benchPublishers), http.StatusCreated, keepCSC},
		{
			http.MethodDelete, func(w *ctlWorker) string { return cscPath + "/" + w.made }, nil,
			http.StatusNoContent, nil,
		},
	}},
	{"UpdateCodeSigningConfig", true, []ctlCall{
		{http.MethodPut, cscOf, fixed(`{"Description":"changed"}`), http.StatusOK, nil},
	}},
	{"GetCodeSigningConfig", false, []ctlCall{{http.MethodGet, cscOf, nil, http.StatusOK, nil}}},
	{"ListCodeSigningConfigs", false, []ctlCall{{
		http.MethodGet, func(*ctlWorker) string { return cscPath }, nil, http.StatusOK, nil,
	}}},
	{"ListFunctionsByCodeSigningConfig", false, []ctlCall{{
		http.MethodGet, func(w *ctlWorker) string { return cscOf(w) + "/functions" }, nil, http.StatusOK, nil,
	}}},
	{"PutFunctionCodeSigningConfig", true, []ctlCall{
		{http.MethodPut, fnCSCOf, func(w *ctlWorker) []byte { return w.cscBody }, http.StatusOK, nil},
	}},
	{"PutFunctionCodeSigningConfig+Delete", true, []ctlCall{
		{http.MethodPut, fnCSCOf, func(w *ctlWorker) []byte { return w.cscBody }, http.StatusOK, nil},
		{http.MethodDelete, fnCSCOf, nil, http.StatusNoContent, nil},
	}},
	{"GetFunctionCodeSigningConfig", false, []ctlCall{{http.MethodGet, fnCSCOf, nil, http.StatusOK, nil}}},
	{"PutFunctionRecursionConfig", true, []ctlCall{{
		http.MethodPut, func(w *ctlWorker) string { return recursionPath + w.fn + "/recursion-config" },
		fixed(`{"RecursiveLoop":"Allow"}`), http.StatusOK, nil,
	}}},
	{"GetFunctionRecursionConfig", false, []ctlCall{{
		http.MethodGet, func(w *ctlWorker) string { return recursionPath + w.fn + "/recursion-config" }, nil,
		http.StatusOK, nil,
	}}},
	{"PutRuntimeManagementConfig", true, []ctlCall{{
		http.MethodPut, func(w *ctlWorker) string { return runtimeMgmtPath + w.fn + "/runtime-management-config" },
		fixed(`{"UpdateRuntimeOn":"Manual","RuntimeVersionArn":"arn:aws:lambda:us-east-1::runtime:abc"}`),
		http.StatusOK, nil,
	}}},
	{"GetRuntimeManagementConfig", false, []ctlCall{{
		http.MethodGet, func(w *ctlWorker) string { return runtimeMgmtPath + w.fn + "/runtime-management-config" },
		nil, http.StatusOK, nil,
	}}},
}

func BenchmarkFunctionControl(b *testing.B) {
	for _, op := range ctlOps {
		for _, persisted := range []bool{false, true} {
			if persisted && !op.change {
				continue
			}

			for _, workers := range []int{1, 16} {
				b.Run(cellName(persisted, fmt.Sprintf("op=%s/concurrency=%d", op.name, workers)), func(b *testing.B) {
					benchControl(b, op, persisted, workers, 0)
				})
			}
		}
	}
}

// BenchmarkDeleteLayerVersion publishes a version of a layer and deletes it,
// in a region that holds 10 and then 1,000 other functions, each of which
// names the layer's first version: a delete looks for a function that still
// names the version's package before it removes the package. With
// persistence off it took 29 µs at 10 functions and 93 µs at 1,000 on an M1
// Max.
func BenchmarkDeleteLayerVersion(b *testing.B) {
	var op ctlOp

	for _, o := range ctlOps {
		if o.name == "PublishLayerVersion+DeleteLayerVersion" {
			op = o
		}
	}

	for _, persisted := range []bool{false, true} {
		for _, functions := range []int{10, 1000} {
			b.Run(cellName(persisted, fmt.Sprintf("functions=%d", functions)), func(b *testing.B) {
				benchControl(b, op, persisted, 1, functions)
			})
		}
	}
}

// benchControl runs op on workers callers, in a region that also holds
// others functions that name the first caller's layer.
func benchControl(b *testing.B, op ctlOp, persisted bool, workers, others int) {
	l := newBenchLambda(b, persisted)
	lambda.SetConnect(l.p, func(context.Context) (lambda.Engine, error) {
		return nil, errors.New("no container engine in a benchmark")
	})

	code := benchZip(b, 1<<10)
	layerBody, err := json.Marshal(layerPublish(code))
	require.NoError(b, err)

	ws := make([]*ctlWorker, workers)

	for worker := range workers {
		w := &ctlWorker{fn: workerName(worker), layer: workerName(worker), layerBody: layerBody, sink: newSink()}
		ws[worker] = w

		l.must(b, http.MethodPost, layerVersionsOf(w), json.RawMessage(layerBody), http.StatusCreated)
		l.must(b, http.MethodPost, layerPolicyOf(w), layerGrant("keep"), http.StatusCreated)

		create := zipBody(w.fn, code)
		create[fieldPublish] = true
		l.must(b, http.MethodPost, functionsPath, create, http.StatusCreated)
		lambda.SettleAll(l.p)
		l.must(b, http.MethodPost, functionsPath+"/"+w.fn+"/aliases",
			obj{fieldName: aliasLive, fieldFunctionVersion: "1"}, http.StatusCreated)
		l.must(b, http.MethodPost, urlOf(w), obj{fieldAuthType: authNone}, http.StatusCreated)
		l.must(b, http.MethodPut, provisionedOf(w), obj{fieldProvisions: 1}, http.StatusAccepted)

		answer, err := l.answer(http.MethodPost, cscPath, []byte(benchPublishers), http.StatusCreated)
		require.NoError(b, err)
		require.NoError(b, keepCSC(w, answer))

		w.csc, w.made = w.made, ""
		arn, err := url.PathUnescape(w.csc)
		require.NoError(b, err)
		w.cscBody, err = json.Marshal(cscARN{ARN: arn})
		require.NoError(b, err)
		l.must(b, http.MethodPut, fnCSCOf(w), json.RawMessage(w.cscBody), http.StatusOK)
	}

	for i := range others {
		create := zipBody("other-"+strconv.Itoa(i), code)
		create[fieldLayers] = []string{layerPrefix + ws[0].layer + ":1"}
		l.must(b, http.MethodPost, functionsPath, create, http.StatusCreated)
	}

	lambda.SettleAll(l.p)
	lambda.WaitWork(l.p)

	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(workers, func(worker int) error {
			w := ws[worker]

			for _, call := range op.calls {
				var body []byte
				if call.body != nil {
					body = call.body(w)
				}

				if call.keep == nil {
					err := l.send(w.sink, call.method, call.path(w), body, call.want)
					if err != nil {
						return err
					}

					continue
				}

				answer, err := l.answer(call.method, call.path(w), body, call.want)
				if err != nil {
					return err
				}

				err = call.keep(w, answer)
				if err != nil {
					return err
				}
			}

			return nil
		})
		require.NoError(b, err)
	}
}

// answer serves one call, fails on any status but want, and returns the
// answer's body.
func (l *benchLambda) answer(method, path string, body []byte, want int) ([]byte, error) {
	req, err := http.NewRequestWithContext(context.Background(), method, "http://localhost:4566"+path,
		bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build %s %s: %w", method, path, err)
	}

	req.Header = lambdaHeader()
	rec := httptest.NewRecorder()
	l.h.ServeHTTP(rec, req)

	if rec.Code != want {
		return nil, fmt.Errorf("%s %s answered %d: %s", method, path, rec.Code, rec.Body.String())
	}

	return rec.Body.Bytes(), nil
}
