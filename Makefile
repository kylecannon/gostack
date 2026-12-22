# The Go toolchain is pinned by go.mod: the `toolchain` line, or the `go` line
# when there is no toolchain line and the go line has a full patch version
# (`go 1.26.0`, not `go 1.26`). A trailing `//` comment is allowed on either
# line. Exporting it here gives every make target that release, and overrides
# the GOTOOLCHAIN=local that setup-go sets in CI. The Makefile stops when
# neither line yields a pin, because an empty pin would let go pick any
# toolchain. Editors and gopls do not read this file:
# `export GOTOOLCHAIN=$(make -s toolchain)` gives them the same pin.
GOTOOLCHAIN := $(or $(shell sed -n 's/^toolchain[[:space:]]\{1,\}\([^[:space:]]\{1,\}\).*/\1/p' go.mod),$(shell sed -n 's/^go[[:space:]]\{1,\}\([0-9]\{1,\}\.[0-9]\{1,\}\.[0-9]\{1,\}\)\([[:space:]].*\)\{0,1\}$$/go\1/p' go.mod))
$(if $(GOTOOLCHAIN),,$(error go.mod has no toolchain line and its go line is not a full patch version (go X.Y.Z), so the Go toolchain is not pinned))
export GOTOOLCHAIN

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

# golangci-lint lives in its own module, tools/go.mod. It requires the previous
# Go release, so the two modules carry separate `go` lines and the product
# go.mod holds none of the linter's dependencies. The linter is built with the
# product's pinned toolchain, so a toolchain bump needs a golangci-lint release
# that supports that Go version.
LINT := go tool -modfile=tools/go.mod golangci-lint
# govulncheck is a tool in the same module. It reports only vulnerabilities the
# code can reach and exits non-zero on one.
VULNCHECK := go tool -modfile=tools/go.mod govulncheck

# The pre-commit gate narrows these to the staged files:
#   make fmt FMT_ARGS="--diff <files>"   make lint PKGS="<./dir ...>"
#   make -s packages FILES="<files>"
FMT_ARGS ?=
PKGS ?= ./...
FILES ?=

# Parity oracle (docs/architecture.md, "Parity oracle"). Needs Docker.
#   make parity-baseline SERVICES=sqs,sts   LocalStack's own result, built from the pinned checkout
#   make parity SERVICES=sqs,sts            the same suite against GOSTACK_IMAGE
#   make parity-check                       ledger unit tests, then fail when a gostack pass at PARITY_BASE stops passing unlisted in parity/demotions.yaml
#   make parity-prune [DRY_RUN=1]           drop ledger rows whose test is gone from the pinned checkout, listing passing ones in parity/demotions.yaml
# Both runs merge into parity/ledger/<service>.json and rewrite docs/parity.md,
# and then docs/features.md (make features), which states each service's status
# from the ledger. That refresh never changes the run's exit status: when it
# fails, for want of go or a module cache, it prints one warning line. CI=true
# skips it: ci.yml's features-check holds the committed page.
SERVICES ?= sqs,sts
GOSTACK_IMAGE ?= ghcr.io/kylecannon/gostack:latest
PARITY_BASE ?= HEAD
# CI passes an empty value when the event has no base (a manual run).
ifeq ($(strip $(PARITY_BASE)),)
PARITY_BASE := HEAD
endif

# The LocalStack image parity-baseline builds, and parity-diff and the system bench run.
LOCALSTACK_IMAGE ?= gostack-parity-localstack:8b9a79f
# The gresau/localstack-persist image the system bench measures as the reference of the
# persistence-on cells. Keep it in step with defaultLocalstackPersistImage in bench/run.go.
LOCALSTACK_PERSIST_IMAGE ?= gresau/localstack-persist:4.14.0

# Differential parity (docs/architecture.md, "Differential parity"). Needs Docker.
#   make parity-diff                     the same SDK calls against the gostack image and LOCALSTACK_IMAGE;
#                                        docs/standards.md, "Gates", says when it fails. The gostack image
#                                        is IMAGE, built first from this tree by make image, unless
#                                        GOSTACK_IMAGE is given; never the published one. SERVICES
#                                        defaults to every service parity/diff registers. Neither image is
#                                        pulled. The report goes to PARITY_DIFF_OUT. PARITY_DIFF_ARGS passes
#                                        flags, e.g. "-case gen/update -seed 42" to replay one generated case.
PARITY_DIFF_OUT ?= bin/parity-diff
PARITY_DIFF_ARGS ?=
PARITY_DIFF_IMAGE = $(if $(filter file,$(origin GOSTACK_IMAGE)),$(IMAGE),$(GOSTACK_IMAGE))
PARITY_DIFF_SERVICES = $(if $(filter file,$(origin SERVICES)),,$(SERVICES))
export SERVICES GOSTACK_IMAGE


comma := ,
space := $(subst ,, )

# The services gen regenerates, as botocore service names. A later service adds
# its name here and an entry in codegen/cmd/gostack-codegen/config.go.
GEN_SERVICES ?= sts sqs s3 dynamodb dynamodbstreams sns kms secretsmanager ssm iam ses logs stepfunctions lambda

# How long each fuzz target runs under `make fuzz`.
FUZZTIME ?= 30s


# Container images, for the local architecture (docs/architecture.md, Container).
#   make image        docker/Dockerfile      -> $(IMAGE)
#   make image-slim   docker/Dockerfile.slim -> $(IMAGE_SLIM)
# The release workflow builds the same files for amd64 and arm64.
IMAGE ?= gostack:dev
IMAGE_SLIM ?= $(IMAGE)-slim
DOCKER ?= docker
IMAGE_BUILD_ARGS = --build-arg GOTOOLCHAIN=$(GOTOOLCHAIN) --build-arg VERSION=$(VERSION)


# Benchmarks (docs/standards.md, "Benchmarks").
#   make bench               every Benchmark* in the repo, BENCH_COUNT runs of BENCH_TIME each, into
#                            BENCH_OUT. BENCH_TIME is 500ms, half of go test's default, so that the
#                            matrix at -count=10 stays inside its 15 minute budget. BENCH_PKGS
#                            narrows it, e.g. BENCH_PKGS="./internal/route/...".
#   make bench-ab BASE=<dir> HEAD=<dir>
#                            the CI comparison: the same benchmarks on two checkouts, measured
#                            interleaved. It runs BENCH_COUNT rounds of one run each, in the order
#                            base head, head base, ..., so drift over the job lands on both sides,
#                            and links both trees' benchmark binaries with a new function layout
#                            before each round, so a layout shift is not read as a regression.
#                            Writes BENCH_BASE_OUT
#                            and BENCH_HEAD_OUT for benchstat. Each tree builds with its own pinned
#                            toolchain. With no BENCH_PLAN it runs every benchmark; BENCH_PLAN names
#                            a file of "<import path> <bench regex>" lines, one CI shard's share, and
#                            the target fails when the plan is missing, empty or malformed, or names
#                            a package a tree holds no benchmark of. A regex that matches no
#                            benchmark of its package does not fail it: `bench join` does.
#   make bench-select BASE=<dir> HEAD=<dir>
#                            what CI compares: builds both trees' benchmark binaries at one layout,
#                            keeps the packages whose binary differs, and packs them into shards of
#                            about BENCH_SHARD_BUDGET, a unit past that into a shard of its own, and
#                            fails a unit past BENCH_SHARD_LIMIT, what a shard job holds (go run
#                            ./bench select). Writes the shards to BENCH_MATRIX and prints the
#                            selection.
#   make bench-system      the system bench, full profile: builds the images, measures gostack,
#                            gostack-slim, the LocalStack image the parity harness built (make
#                            parity-baseline) and gresau/localstack-persist for the persistence-on
#                            cells, writes bench/results/<date>-<sha>.json and .md, then
#                            compares the run with the newest committed result of the same host
#                            (go run ./bench compare). Needs Docker. Takes over an hour.
#   make bench-system-quick  the quick profile for gostack alone: builds one image, writes under
#                            bin/bench-system, compares the same way. Takes about 5 minutes.
#   make bench-system-large  the large profile for gostack alone: large tables in a container with a
#                            memory limit (BENCH_LARGE_MEMORY; bench/doc.go, "The large profile", has
#                            the default), loaded for BENCH_LARGE_ARGS' -duration. Writes under
#                            bin/bench-system-large and compares with nothing. Takes over an hour. To
#                            measure two images in alternation add -base-image <image> -base-commit
#                            <sha> -base-out <dir> to BENCH_LARGE_ARGS.
#   make bench-system-soak   the soak profile for gostack and the LocalStack image: the mixed
#                            cross-service cells, then the mixed workload on one container of each
#                            for BENCH_SOAK_ARGS' -soak-segments of -soak-segment (bench/doc.go, "The
#                            soak profile", has the defaults: an hour a target). Writes under
#                            bin/bench-system-soak and compares with nothing.
# BENCH_SYSTEM_ARGS passes flags to `bench run`, e.g. "-reps 1". A -duration of 1s or less leaves
# persistence-on cells with no save in them (they save every second). Container names and
# the load generator image carry the tag of IMAGE, so runs of different tags do not collide.
BENCH_COUNT ?= 10
BENCH_TIME ?= 500ms
BENCH_PKGS ?= ./...
BENCH_OUT ?= bin/bench.txt
BENCH_AB_DIR ?= bin/bench-ab
BENCH_BASE_OUT ?= $(BENCH_AB_DIR)/base.txt
BENCH_HEAD_OUT ?= $(BENCH_AB_DIR)/head.txt
BENCH_PLAN ?=
BENCH_BUILD_FLAGS ?=
BENCH_SELECT_DIR ?= bin/bench-select
BENCH_MATRIX ?= $(BENCH_SELECT_DIR)/matrix.json
BENCH_SHARD_BUDGET ?= 40m
# The shard job's timeout-minutes in .github/workflows/bench.yml.
BENCH_SHARD_LIMIT ?= 60m
# bench-ab runs this Makefile in each tree, so that tree's go.mod pins the toolchain.
BENCH_MAKEFILE := $(abspath $(firstword $(MAKEFILE_LIST)))
BENCH_SYSTEM_ARGS ?=
BENCH_TAG = $(lastword $(subst :, ,$(IMAGE)))
# The image and the names every bench-system target gives `bench run`.
BENCH_IMAGE_FLAGS = -gostack-image $(IMAGE) -loadgen-image gostack-bench-loadgen:$(BENCH_TAG) \
	-name-suffix -$(BENCH_TAG)
BENCH_RUN = $(BENCH_IMAGE_FLAGS) -slim-image $(IMAGE_SLIM) -localstack-image $(LOCALSTACK_IMAGE) \
	-localstack-persist-image $(LOCALSTACK_PERSIST_IMAGE) -compare-dir bench/results $(BENCH_SYSTEM_ARGS)
# bench-system-large runs one repetition of a cell, because a cell fills a table before it
# measures. BENCH_LARGE_MEMORY, when set, is the container limit; when not, the bench's own default.
BENCH_LARGE_MEMORY ?=
BENCH_LARGE_ARGS ?= -reps 1 -duration 30s
# bench-system-soak passes these to `bench run`, e.g. "-soak-segments 3 -soak-segment 1m".
BENCH_SOAK_ARGS ?=


.PHONY: fmt lint vulncheck fix fix-check test build tidy-check toolchain packages gen gen-check features features-check features-localstack features-localstack-check benchmarks benchmarks-check fuzz parity parity-diff parity-baseline parity-check parity-prune image image-slim licenses-check smoke release-check bench bench-ab bench-build bench-select bench-system bench-system-quick bench-system-large bench-system-soak

fmt:
	$(LINT) fmt $(FMT_ARGS)

# golangci-lint run takes a machine-wide lock in the temp directory and exits 3
# ("parallel golangci-lint is running") when another run holds it for more than
# five seconds, which two worktrees linting at once hit. The flag skips the
# lock. golangci-lint keeps its own cache, under <UserCacheDir>/golangci-lint
# (GOLANGCI_LINT_CACHE moves it), in a copy of the code of Go's build cache,
# which documents that cache as safe for several processes on one machine.
# golangci-lint fmt takes no lock.
lint:
	$(LINT) run --allow-parallel-runners $(PKGS)

# Fails when a vulnerability in the module graph is reachable from the code.
vulncheck:
	$(VULNCHECK) ./...

# go fix applies the analyzers that ship with the pinned toolchain, so the code
# follows the Go release and not the linter's release cycle. It skips generated
# files; codegen emits modern code instead. -diff prints what fix would change
# and exits 1 when there is something, which fails fix-check.
fix:
	go fix $(PKGS)

fix-check:
	go fix -diff $(PKGS)

test:
	go test -race $(PKGS)

build:
	go build -ldflags "-X main.version=$(VERSION)" -o bin/gostack ./cmd/gostack

# Fails when go.mod or tools/go.mod is not tidy. Runs under the pinned toolchain.
tidy-check:
	go mod tidy -diff
	go -C tools mod tidy -diff

# The generated code gen-check holds to the generator: the services, and the
# test-only services of the rest protocol fixtures.
GEN_DIRS := internal/api internal/protocol/restxml/fixturegen_test internal/protocol/restjson/fixturegen_test \
	internal/service/stepfunctions/asl/mockshape/shapes_gen.go

# Regenerates internal/api/<service> from the vendored specs, and a service for
# each rest protocol fixture group under internal/protocol/<protocol>/fixturegen_test.
gen:
	go run ./codegen/cmd/gostack-codegen -services $(subst $(space),$(comma),$(strip $(GEN_SERVICES)))
	go run ./codegen/cmd/gostack-codegen -fixtures internal/protocol/testdata/botocore -out internal/protocol
	go run ./codegen/cmd/gostack-codegen -mockshapes internal/service/stepfunctions/asl/mockshape/shapes_gen.go

# Fails when regenerating changes generated code: a modified file, or a
# generated file that is not tracked yet, which git diff alone would not show.
gen-check: gen
	git diff --exit-code -- $(GEN_DIRS)
	@untracked=$$(git ls-files --others --exclude-standard -- $(GEN_DIRS)); \
	if [ -n "$$untracked" ]; then echo "untracked generated files:" >&2; echo "$$untracked" >&2; exit 1; fi

# docs/features.md states, per service, the operations the binary implements and
# the status the parity ledger gives it. Test_featureFacts (cmd/gostack) writes
# the registered services' facts to a temporary file and parity/features.py
# renders the page from it, so a page is never written by hand. features-check
# renders the same page and fails when docs/features.md differs; it changes no
# file.
define run-features
facts=$$(mktemp) && log=$$(mktemp) && trap 'rm -f "$$facts" "$$log"' EXIT && \
{ GOSTACK_FEATURES_FACTS="$$facts" go test -race -count=1 -run '^Test_featureFacts$$' ./cmd/gostack >"$$log" 2>&1 || { cat "$$log" >&2; exit 1; }; } && \
python3 parity/features.py $(1) --facts "$$facts"
endef

features:
	@$(call run-features,write)

features-check:
	@$(call run-features,check)

# parity/features-localstack.json holds, per service gostack builds, the
# operations LocalStack Community implements, read from the code of the pinned
# LocalStack checkout (git show at the SOURCES.lock commit) and moto's vendored
# coverage file. features and features-check read the committed file, so they
# need neither the checkout nor the network. LOCALSTACK_DIR picks the checkout.
# features-localstack-check fails when the committed file is not what the
# checkout derives; parity.yml runs it.
features-localstack:
	python3 -I parity/localstack_operations.py write $(if $(LOCALSTACK_DIR),--localstack $(LOCALSTACK_DIR))

features-localstack-check:
	python3 -I parity/localstack_operations.py check $(if $(LOCALSTACK_DIR),--localstack $(LOCALSTACK_DIR))

# docs/benchmarks.md sets gostack against LocalStack, per service, from the
# newest committed result under bench/results (`go run ./bench page`). It reads
# the result files only: no Docker, no network. benchmarks-check fails when the
# page differs from what the results write, and changes no file.
benchmarks:
	go run ./bench page

benchmarks-check:
	go run ./bench page -check

# Runs every Fuzz* function in a *_test.go file for FUZZTIME each, e.g.
# `make fuzz FUZZTIME=5s`. go test accepts one -fuzz target and one package at a
# time, so each target has its own invocation. A crash does not stop the loop:
# the remaining targets still run and the target fails at the end. With
# FUZZ_SHARDS=n and FUZZ_SHARD=i (0 to n-1) only every nth target, from the
# ith, runs, so n jobs together run each target once.
FUZZ_SHARDS ?= 1
FUZZ_SHARD ?= 0
# The recipe reads these from the environment and checks them first, so a value
# never reaches the shell as text. Make itself expands a $(...) in a value given
# on its command line before the recipe runs; CI sets FUZZTIME in the
# environment instead.
export FUZZTIME FUZZ_SHARDS FUZZ_SHARD

fuzz:
	@case "$$FUZZTIME" in ''|*[!0-9a-z.]*|[!0-9]*) echo "FUZZTIME must be a duration such as 60s or 5m, or a count such as 1000x: got '$$FUZZTIME'" >&2; exit 2;; esac; \
	for v in "$$FUZZ_SHARDS" "$$FUZZ_SHARD"; do \
		case "$$v" in ''|*[!0-9]*|0?*|????*) echo "FUZZ_SHARDS and FUZZ_SHARD must be whole numbers below 1000, with no leading zero: got '$$v'" >&2; exit 2;; esac; \
	done; \
	if [ "$$FUZZ_SHARDS" -lt 1 ] || [ "$$FUZZ_SHARD" -ge "$$FUZZ_SHARDS" ]; then \
		echo "FUZZ_SHARD must be below FUZZ_SHARDS, and FUZZ_SHARDS at least 1: got $$FUZZ_SHARD of $$FUZZ_SHARDS" >&2; exit 2; \
	fi; \
	status=0; n=0; \
	for file in $$(grep -rl --include='*_test.go' '^func Fuzz' . | sort); do \
		for target in $$(sed -n 's/^func \(Fuzz[A-Za-z0-9_]*\)(.*/\1/p' "$$file"); do \
			if [ $$((n % FUZZ_SHARDS)) -eq "$$FUZZ_SHARD" ]; then \
				echo "fuzz $$target in $$(dirname "$$file") for $$FUZZTIME"; \
				go test -run '^$$' -fuzz "^$$target\$$" -fuzztime "$$FUZZTIME" "$$(dirname "$$file")" || status=1; \
			fi; \
			n=$$((n + 1)); \
		done; \
	done; \
	exit $$status

# Prints the pinned toolchain, for `export GOTOOLCHAIN=$(make -s toolchain)`.
toolchain:
	@echo $(GOTOOLCHAIN)

# Prints the packages that hold FILES, through scripts/go-packages.sh, so the
# script runs under the pinned toolchain. Exits non-zero when go list fails.
packages:
	@scripts/go-packages.sh $(FILES)

# The refresh of docs/features.md after a parity run: one warning line, and the
# parity run's exit status, when it fails.
FEATURES_REFRESH = @$(MAKE) --no-print-directory features >/dev/null 2>&1 || echo "warning: docs/features.md was not refreshed; run make features"

parity:
	parity/run.sh gostack
	$(if $(filter true,$(CI)),,$(FEATURES_REFRESH))

parity-diff: $(if $(filter file,$(origin GOSTACK_IMAGE)),image)
	go run ./parity/diff $(if $(PARITY_DIFF_SERVICES),-services $(PARITY_DIFF_SERVICES)) -a-image $(PARITY_DIFF_IMAGE) \
		-b-image $(LOCALSTACK_IMAGE) -out $(PARITY_DIFF_OUT) $(PARITY_DIFF_ARGS)

parity-baseline:
	PARITY_LOCALSTACK_IMAGE=$(LOCALSTACK_IMAGE) parity/run.sh localstack
	$(if $(filter true,$(CI)),,$(FEATURES_REFRESH))

# Runs the ledger's unit tests, then compares the working-tree ledger with the
# one at PARITY_BASE (default HEAD; on a pull request CI passes the base parent
# of the merge commit it tests).
parity-check:
	PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s parity -p 'test_*.py'
	python3 parity/ledger.py check --base $(PARITY_BASE)

# Collects the tests of the pinned LocalStack checkout in the runner image and
# removes the ledger rows whose test is gone; a removed gostack pass is written to
# parity/demotions.yaml as gone upstream. DRY_RUN=1 lists them and changes
# nothing (make takes a bare --dry-run for itself). LOCALSTACK_DIR picks the checkout.
parity-prune:
	python3 parity/ledger.py prune $(if $(LOCALSTACK_DIR),--localstack $(LOCALSTACK_DIR)) $(if $(DRY_RUN),--dry-run)
	$(if $(or $(filter true,$(CI)),$(DRY_RUN)),,$(FEATURES_REFRESH))

image:
	$(DOCKER) build -f docker/Dockerfile $(IMAGE_BUILD_ARGS) -t $(IMAGE) .

image-slim:
	$(DOCKER) build -f docker/Dockerfile.slim $(IMAGE_BUILD_ARGS) -t $(IMAGE_SLIM) .

# licenses-check fails unless each image holds LICENSE, NOTICE and a licence
# file for every module in its binary's build info (scripts/check-licenses.sh).
# It checks the images as built: run make image image-slim first.
licenses-check:
	DOCKER='$(DOCKER)' scripts/check-licenses.sh $(IMAGE)
	DOCKER='$(DOCKER)' scripts/check-licenses.sh $(IMAGE_SLIM)

# Runs IMAGE the way the README does and checks every built service, then a
# kill and restart on a volume. SMOKE_VERSION, when set, must match the
# version the image reports. Needs Docker; scripts/smoke.sh lists the knobs.
# IMAGE reaches the script through the environment, never through the shell
# command line, and the script refuses anything but a plain image reference.
smoke: export SMOKE_IMAGE = $(IMAGE)
smoke:
	@test -n "$$SMOKE_IMAGE" || { echo "usage: make smoke IMAGE=<ref>" >&2; exit 2; }
	@scripts/smoke.sh "$$SMOKE_IMAGE"

# Tests the tag, latest and gate rules release.yml runs through scripts/release.sh.
release-check:
	scripts/release_test.sh

# -run '^$' skips the tests. -vet=off because go test starts the first
# package's benchmarks once every test binary is linked, while vet of the later
# packages still runs: on a 2-CPU runner that halves the speed of the first
# cells measured (SQ-160). make test and make lint run vet. The output goes to a
# file for benchstat and is printed after; a failing run prints what it wrote
# and fails, which a pipe to tee would not.
bench:
	@mkdir -p $(dir $(BENCH_OUT))
	go test -run '^$$' -vet=off -bench . -benchmem -benchtime=$(BENCH_TIME) -count=$(BENCH_COUNT) -timeout 30m $(BENCH_PKGS) >$(BENCH_OUT) || { cat $(BENCH_OUT); exit 1; }
	@cat $(BENCH_OUT)

# bench-ab measures BASE and HEAD in alternating rounds, so that a runner that
# speeds up or slows down during the job moves both sides alike. Before each
# round both trees' binaries are linked again with a new function layout
# (-randlayout): seed 2r-1 for the base and 2r for the head in round r. Where
# the linker puts each function can move a benchmark on its own, so one fixed
# layout per tree can read as a regression in code that did not change; a new
# layout per round turns that into spread within each side. The two sides never share a
# seed: identical code with one seed links identically, so an A/A comparison
# would never see layout spread, while different code with one seed gets
# unrelated layouts anyway. The first round compiles, every later one only
# relinks from the build cache, and all linking happens before the round's
# first measurement, so no compile, link or cold cache sits inside a measured
# run. The binaries run with -vet=off for the reason given above bench. A round
# runs every benchmark of one tree once (-test.count=1); the rounds go base
# head, head base, ..., so a steady drift cancels. A failing link or round
# prints what went wrong and fails. BENCH_PLAN, a file of "<import path>
# <bench regex>" lines that `make bench-select` writes for each CI shard, limits
# both trees to the packages it names and each package to the benchmarks its
# regex matches; without it every benchmark runs. A plan that is missing, empty
# or names a package a tree holds no benchmark of fails the build (bench-build).
bench-ab:
	@test -n "$(BASE)" && test -n "$(HEAD)" || { echo 'usage: make bench-ab BASE=<dir> HEAD=<dir>' >&2; exit 2; }
	@mkdir -p $(dir $(BENCH_BASE_OUT)) $(dir $(BENCH_HEAD_OUT))
	@: >$(BENCH_BASE_OUT); : >$(BENCH_HEAD_OUT)
	@round=1; while [ $$round -le $(BENCH_COUNT) ]; do \
		start=$$(date +%s); \
		$(MAKE) -s --no-print-directory -C $(BASE) -f $(BENCH_MAKEFILE) bench-build \
			BENCH_BIN=$(abspath $(BENCH_AB_DIR))/base BENCH_LAYOUT=$$((2 * round - 1)) \
			BENCH_PLAN=$(if $(BENCH_PLAN),$(abspath $(BENCH_PLAN))) || exit 1; \
		$(MAKE) -s --no-print-directory -C $(HEAD) -f $(BENCH_MAKEFILE) bench-build \
			BENCH_BIN=$(abspath $(BENCH_AB_DIR))/head BENCH_LAYOUT=$$((2 * round)) \
			BENCH_PLAN=$(if $(BENCH_PLAN),$(abspath $(BENCH_PLAN))) || exit 1; \
		echo "round $$round/$(BENCH_COUNT) link: $$(($$(date +%s) - start))s"; \
		if [ $$((round % 2)) -eq 1 ]; then order='base head'; else order='head base'; fi; \
		for side in $$order; do \
			if [ $$side = base ]; then out=$(BENCH_BASE_OUT); else out=$(BENCH_HEAD_OUT); fi; \
			start=$$(date +%s); \
			while read -r bin dir bench pkg; do \
				(cd "$$dir" && "$(abspath $(BENCH_AB_DIR))/$$side/$$bin" -test.run '^$$' -test.bench "$$bench" -test.benchmem \
					-test.benchtime=$(BENCH_TIME) -test.count=1 -test.timeout=30m </dev/null) >>"$$out" || { cat "$$out"; exit 1; }; \
			done <$(abspath $(BENCH_AB_DIR))/$$side/manifest; \
			echo "round $$round/$(BENCH_COUNT) $$side: $$(($$(date +%s) - start))s"; \
		done; \
		round=$$((round + 1)); \
	done

# Builds the test binary of every package of the current tree with a
# "func Benchmark" line in a _test.go file (a grep, so a fixture string counts
# too: `bench select` drops a package whose binary lists no benchmark) into BENCH_BIN (an absolute path) and lists each as
# "<binary> <package dir> <bench regex> <import path>" in BENCH_BIN/manifest.
# bench-ab and bench-select run it in each tree with -C, so that tree's go.mod
# sets GOTOOLCHAIN. BENCH_LAYOUT, when set to a nonzero number, links with
# -randlayout=BENCH_LAYOUT, which shuffles the order of the functions in the
# binary with that seed. BENCH_PLAN (an absolute path) builds only the packages
# it names, with its regex; otherwise every package gets ".". The build fails
# when the plan is missing or empty, has a line that is not "<import path> <bench
# regex>" or names a package twice, or names a package this tree holds no
# benchmark of: a plan that built nothing would measure nothing and pass.
# BENCH_BUILD_FLAGS adds flags to go test -c. A binary's name is its import path
# with each _ written _u and each / written _s, so no two paths share one.
bench-build:
	@rm -rf $(BENCH_BIN) && mkdir -p $(BENCH_BIN) && : >$(BENCH_BIN)/manifest
	@if [ -n "$(BENCH_PLAN)" ]; then \
		test -s "$(BENCH_PLAN)" || { echo 'bench-build: BENCH_PLAN $(BENCH_PLAN) is missing or empty' >&2; exit 1; }; \
		awk 'NF == 0 { next } { n++ } NF != 2 || seen[$$1]++ { bad = 1; print "bench-build: BENCH_PLAN line is not a new <import path> <bench regex>: " $$0 > "/dev/stderr" } END { if (n == 0) { print "bench-build: BENCH_PLAN names no package" > "/dev/stderr"; bad = 1 } exit bad }' "$(BENCH_PLAN)" || exit 1; \
	fi
	@go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}} {{.Dir}}{{end}}' $(BENCH_PKGS) >$(BENCH_BIN)/packages
	@while read -r pkg dir; do \
		test -n "$$pkg" && grep -qs '^func Benchmark' "$$dir"/*_test.go || continue; \
		bench=.; \
		if [ -n "$(BENCH_PLAN)" ]; then \
			bench="$$(awk -v pkg="$$pkg" '$$1 == pkg { print $$2 }' "$(BENCH_PLAN)")"; \
			test -n "$$bench" || continue; \
		fi; \
		bin="$$(echo "$$pkg" | sed 's/_/_u/g; s|/|_s|g').test"; \
		go test -c -vet=off $(BENCH_BUILD_FLAGS) $(if $(BENCH_LAYOUT),-ldflags=-randlayout=$(BENCH_LAYOUT)) -o "$(BENCH_BIN)/$$bin" "$$pkg" || exit 1; \
		echo "$$bin $$dir $$bench $$pkg" >>$(BENCH_BIN)/manifest; \
	done <$(BENCH_BIN)/packages
	@if [ -n "$(BENCH_PLAN)" ]; then \
		awk 'FILENAME == ARGV[1] { built[$$4] = 1; next } NF && !built[$$1] { print "bench-build: BENCH_PLAN names " $$1 ", which holds no benchmark here" > "/dev/stderr"; bad = 1 } END { exit bad }' $(BENCH_BIN)/manifest "$(BENCH_PLAN)" || exit 1; \
	fi

# bench-select decides what CI's bench-ab shards compare (docs/standards.md,
# "Benchmarks"). It builds the benchmark binaries of BASE and of HEAD with no
# random layout and -trimpath, which keeps the checkout's path out of the
# binary, and HEAD's again with an empty build cache, to show the build is
# reproducible; then `bench select` keeps the packages whose binaries differ,
# times their benchmarks once, and those only the head holds, and packs the
# compared ones into shards of about BENCH_SHARD_BUDGET, written to
# BENCH_MATRIX.
bench-select:
	@test -n "$(BASE)" && test -n "$(HEAD)" || { echo 'usage: make bench-select BASE=<dir> HEAD=<dir>' >&2; exit 2; }
	@rm -rf $(abspath $(BENCH_SELECT_DIR)) && mkdir -p $(abspath $(BENCH_SELECT_DIR)) $(dir $(abspath $(BENCH_MATRIX)))
	@for side in base head again; do \
		start=$$(date +%s); \
		if [ $$side = base ]; then tree=$(BASE); else tree=$(HEAD); fi; \
		if [ $$side = again ]; then cache=$(abspath $(BENCH_SELECT_DIR))/cache; else cache=$$(go env GOCACHE); fi; \
		GOCACHE=$$cache $(MAKE) -s --no-print-directory -C $$tree -f $(BENCH_MAKEFILE) bench-build \
			BENCH_BIN=$(abspath $(BENCH_SELECT_DIR))/$$side BENCH_BUILD_FLAGS=-trimpath BENCH_LAYOUT= BENCH_PLAN= || exit 1; \
		echo "build $$side: $$(($$(date +%s) - start))s"; \
	done
	@rm -rf $(abspath $(BENCH_SELECT_DIR))/cache
	go run ./bench select -base $(abspath $(BENCH_SELECT_DIR))/base -head $(abspath $(BENCH_SELECT_DIR))/head \
		-again $(abspath $(BENCH_SELECT_DIR))/again -benchtime $(BENCH_TIME) -count $(BENCH_COUNT) \
		-budget $(BENCH_SHARD_BUDGET) -limit $(BENCH_SHARD_LIMIT) -matrix $(abspath $(BENCH_MATRIX))

bench-system: image image-slim
	docker pull $(LOCALSTACK_PERSIST_IMAGE)
	go run ./bench run -profile full $(BENCH_RUN)

bench-system-quick: image
	go run ./bench run -profile quick -out bin/bench-system $(BENCH_RUN)

# No -compare-dir: no committed result holds large cells.
bench-system-large: image
	go run ./bench run -profile large -out bin/bench-system-large $(BENCH_IMAGE_FLAGS) \
		$(if $(BENCH_LARGE_MEMORY),-memory $(BENCH_LARGE_MEMORY)) $(BENCH_LARGE_ARGS)

# No -compare-dir: no committed result holds a soak to compare with.
bench-system-soak: image
	go run ./bench run -profile soak -out bin/bench-system-soak $(BENCH_IMAGE_FLAGS) \
		-localstack-image $(LOCALSTACK_IMAGE) $(BENCH_SOAK_ARGS)
