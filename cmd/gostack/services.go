package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kylecannon/gostack/internal/blob"
	"github.com/kylecannon/gostack/internal/config"
	"github.com/kylecannon/gostack/internal/persist"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/dynamodb"
	"github.com/kylecannon/gostack/internal/service/dynamodbstreams"
	"github.com/kylecannon/gostack/internal/service/iam"
	"github.com/kylecannon/gostack/internal/service/kms"
	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/kylecannon/gostack/internal/service/logs"
	"github.com/kylecannon/gostack/internal/service/s3"
	"github.com/kylecannon/gostack/internal/service/secretsmanager"
	"github.com/kylecannon/gostack/internal/service/ses"
	"github.com/kylecannon/gostack/internal/service/sns"
	"github.com/kylecannon/gostack/internal/service/sqs"
	"github.com/kylecannon/gostack/internal/service/ssm"
	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/kylecannon/gostack/internal/service/sts"
)

// s3Service and lambdaService are S3's and Lambda's names in the catalog and
// in PERSIST_*.
const (
	s3Service     = "s3"
	lambdaService = "lambda"
)

// providers are the registered services. They are built once, because the
// gateway serves them, persistence saves them and the state routes reset them,
// and all three have to reach the same instance.
type providers struct {
	regs []service.Registration

	// s3 takes the persistence engine's assets as its body store once its state
	// has loaded (useAssets).
	s3 *s3.Provider
	// sns signs the messages it delivers with its one Signer and serves that
	// Signer's certificate, a protocol path the gateway mounts without it
	// (MountProtocol), so it is built once and shared.
	sns *sns.Provider
	// sts and iam issue access keys whose secrets S3 checks presigned URLs
	// with, and STS answers GetCallerIdentity for an IAM user's key, so both
	// are built here and wired to each other (wire).
	sts *sts.Provider
	iam *iam.Provider
	// lambda takes the persistence engine's assets as its package store, as
	// s3 does.
	lambda *lambda.Provider
}

// newProviders builds the services. changed is how a service reports a change
// the gateway does not see, by its botocore name.
func newProviders(cfg *config.Config, changed func(name string)) *providers {
	p := &providers{
		s3:  s3.New(liveSettings(cfg, s3Settings), blob.NewEphemeral(blob.DefaultSpillDir)),
		sns: sns.New(liveSettings(cfg, snsSettings), changed),
		sts: sts.New(liveSettings(cfg, stsSettings)),
		iam: iam.New(liveSettings(cfg, iamSettings)),

		lambda: lambda.New(liveSettings(cfg, lambdaSettings), changed),
	}
	p.wire()
	p.regs = registrations(cfg, changed, p)

	return p
}

// wire hands the services that read what another one issued the functions to
// read it with. No AWS operation returns the secret of an access key, or the
// user that owns one, so these go straight to the providers rather than
// through the gateway: S3 checks a presigned URL with the secret STS or IAM
// issued for its key, as LocalStack's S3 reads it from moto's IAM, and STS
// answers GetCallerIdentity for an IAM user's key, as moto's STS does.
func (p *providers) wire() {
	p.s3.UseSecrets(p.sts.SecretOf, p.iam.SecretOf)
	p.sts.UseUsers(p.iam.UserOfAccessKey)
}

// registrations lists the services the gateway serves. Adding a service is one
// import and one line here; its Registration carries everything else. A service
// reads its settings through cfg on each call, so an update through
// /_localstack/config reaches it. Its settings mapping is a pure
// func(*config.Settings) T in its own file, settings-<svc>.go, which liveSettings
// wraps on its line here; this file holds no settings code, and parity selection
// reads a change to settings-<svc>.go as a change to that service alone. Keep one
// service to a line: parity selection reads a changed line of this file as a
// change to the services it names.
func registrations(cfg *config.Config, changed func(name string), built *providers) []service.Registration {
	// DynamoDB Streams reads the streams of this DynamoDB provider.
	ddb := dynamodb.New(liveSettings(cfg, dynamodbSettings), changed)

	return []service.Registration{
		sqs.New(liveSettings(cfg, sqsSettings), changed).Registration(),
		built.sts.Registration(),
		built.s3.Registration(),
		ddb.Registration(),
		dynamodbstreams.New(ddb).Registration(),
		kms.New(changed).Registration(),
		built.sns.Registration(),
		secretsmanager.New(changed).Registration(),
		ssm.New().Registration(),
		built.iam.Registration(),
		ses.New().Registration(),
		logs.New().Registration(),
		stepfunctions.New(liveSettings(cfg, stepfunctionsSettings)).Registration(),
		built.lambda.Registration(),
	}
}

// bind gives the services that call other services in this process the
// handler to call them through, normally the gateway's.
func (p *providers) bind(h http.Handler) {
	for i := range p.regs {
		if bindFn := p.regs[i].Bind; bindFn != nil {
			bindFn(h)
		}
	}
}

// closeGrace is how long close waits, once ctx has ended, for a Close that
// honours ctx to notice and return. A Close that stopped at the deadline returns
// within it; one that ignores ctx does not, and is the one left behind.
const closeGrace = 20 * time.Millisecond

// close stops what the services run on their own, such as SQS's message move
// tasks. Every Close runs at once, given ctx, so a slow one takes no time from
// the others. It waits until each has returned or ctx has ended, and for
// closeGrace more once it has. It returns the names of the services whose Close
// had not returned by then. Those cannot be stopped and are left behind, warned
// of by the caller: the process exits next. A Close that returned, even because
// ctx ended, is not one of them.
func (p *providers) close(ctx context.Context) []string {
	var (
		closing  sync.WaitGroup
		returned = make([]atomic.Bool, len(p.regs))
	)

	for i := range p.regs {
		if closeFn := p.regs[i].Close; closeFn != nil {
			closing.Go(func() {
				closeFn(ctx)
				returned[i].Store(true)
			})
		}
	}

	closed := make(chan struct{})

	go func() {
		closing.Wait()
		close(closed)
	}()

	select {
	case <-closed:
		return nil
	case <-ctx.Done():
	}

	grace := time.NewTimer(closeGrace)
	defer grace.Stop()

	select {
	case <-closed:
		return nil
	case <-grace.C:
	}

	var running []string

	for i := range p.regs {
		if p.regs[i].Close != nil && !returned[i].Load() {
			running = append(running, p.regs[i].Metadata.Name)
		}
	}

	return running
}

// liveSettings maps the live configuration onto the settings of a component
// with mapTo. The component asks on every call, so the mapping is redone only
// when an update through /_localstack/config has replaced the snapshot.
func liveSettings[T any](cfg *config.Config, mapTo func(*config.Settings) T) func() T {
	type mapped struct {
		from *config.Settings
		to   T
	}

	var last atomic.Pointer[mapped]

	return func() T {
		current := cfg.Settings()

		if m := last.Load(); m != nil && m.from == current {
			return m.to
		}

		m := &mapped{from: current, to: mapTo(current)}
		last.Store(m)

		return m.to
	}
}

// register hands eng the services whose state is saved. The engine leaves out
// the ones PERSIST_* does not enable.
func (p *providers) register(eng *persist.Engine) {
	for i := range p.regs {
		if snapshotter := p.regs[i].Persist; snapshotter != nil {
			eng.Register(p.regs[i].Metadata.Name, snapshotter)
		}
	}
}

// assetUser is a service that keeps large files as the engine's assets: S3
// its object bodies, Lambda its packages.
type assetUser struct {
	name string
	use  func(blob.Store)
	// unsafe and refused are logged when its assets cannot be opened, and when
	// the startup load refused it.
	unsafe, refused string
}

// assetUsers are the services persist and useAssets give assets to.
func (p *providers) assetUsers() []assetUser {
	return []assetUser{
		{
			name: s3Service, use: p.s3.UseBlobs,
			unsafe:  "s3 bodies are not persisted",
			refused: "s3 bodies are not persisted: the startup load refused s3, its state file or the base dir",
		},
		{
			name: lambdaService, use: p.lambda.UseBlobs,
			unsafe:  "lambda packages are not persisted",
			refused: "lambda packages are not persisted: the startup load refused lambda, its state file or the base dir",
		},
	}
}

// persist opens the assets of each persisted assetUser: after it is
// registered and its dir locked, and before its state loads, so the load can
// sweep them. It returns them by service, leaving out one that is not
// persisted or whose assets directory is unsafe or impossible to make, such as
// on a read-only base dir: the engine has logged it and neither loads nor
// saves that service. Only a service the engine cannot give assets to at all,
// a wiring error, stops the start.
func (p *providers) persist(eng *persist.Engine) (map[string]*persist.Assets, error) {
	opened := map[string]*persist.Assets{}

	for _, user := range p.assetUsers() {
		assets, err := eng.Assets(user.name)

		switch {
		case errors.Is(err, persist.ErrUnsafe):
			slog.Error(user.unsafe, "error", err)
		case err != nil:
			return nil, fmt.Errorf("persist %s: %w", user.name, err)
		case assets != nil:
			opened[user.name] = assets
		default:
		}
	}

	return opened, nil
}

// useAssets makes each assetUser keep its files as assets once the load has
// run, and only when the engine still persists it: one whose assets could not
// be opened, or that the load refused, for its state file or for a base dir it
// could not open at startup, keeps its files in the ephemeral store, since
// nothing would save or sweep them, and health reports it as not persisted.
// loadErr is the load's error, which names the reason. It runs before the
// services serve.
func (p *providers) useAssets(eng *persist.Engine, opened map[string]*persist.Assets, loadErr error) {
	for _, user := range p.assetUsers() {
		assets := opened[user.name]
		if assets == nil {
			continue
		}

		if !eng.Enabled(user.name) {
			slog.Error(user.refused, "error", loadErr)

			continue
		}

		user.use(persist.NewBlobStore(assets))
	}
}
