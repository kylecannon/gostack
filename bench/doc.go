// Command bench is the gostack system benchmark and its regression gate. It
// runs one workload against the gostack images and the LocalStack image the
// parity harness builds, and writes the numbers to bench/results/<date>-<sha>.json
// with a markdown table beside it. The rule it implements is in
// docs/standards.md, "Benchmarks"; this is how.
//
// It lives in the main module, not a module of its own, because aws-sdk-go-v2
// is already a dependency of the SQS tests and the architecture table lists it
// for "tests and bench only". Nothing in the product imports this package, so
// the SDK stays out of the gostack binary.
//
// Seven subcommands share the one binary:
//
//	bench run       the orchestrator, on the host. `make bench-system`,
//	                `make bench-system-quick`, `make bench-system-large` and
//	                `make bench-system-soak` run it.
//	bench compare   the regression gate for result files.
//	bench loadgen   the load generator. The orchestrator cross-compiles this
//	                binary into a scratch image and runs it in a container that
//	                joins the target's network namespace (--network
//	                container:<target>), so the load reaches the target on
//	                127.0.0.1:4566 inside that namespace. Host port 4566 is never
//	                bound and no port is published.
//	bench gate      reads benchstat output on stdin and fails on a regression
//	                past its limit with p<0.001 that the accepted list does not
//	                hold. The limit depends on the cell's tier (headline.yaml)
//	                and the unit: docs/standards.md, "Gate tiers", states it.
//	                It plans a rerun of the time cells that fail (-rerun-plan)
//	                and judges them again on the rerun's output (-rerun), and
//	                fails a headline entry that no row of its package matches.
//	                The bench workflow runs it.
//	bench select    picks the micro benchmark packages whose test binary differs
//	                between the base and the head and packs them into the
//	                bench workflow's shards. `make bench-select` runs it.
//	bench join      joins the output of the shards bench select planned for
//	                benchstat, and fails when one is missing or lacks rows for a
//	                package of its plan. The bench workflow runs it.
//	bench page      writes docs/benchmarks.md from the newest committed result of
//	                each service: gostack against LocalStack, per service. It
//	                reads bench/results/*.json and runs nothing. `make benchmarks`
//	                writes the page and `make benchmarks-check` fails when it
//	                differs from the results; ci.yml runs the check.
//
// # Workloads and cells
//
// A workload (workload.go) is one service's load shape: it names the service,
// the operations it times, its cells, and how to run one cell against an
// endpoint. A file of each service holds them, and mixed.go the workload of
// several services at once. The orchestrator, the result file,
// the report and the compare gate know nothing of the service; they read the
// operations from the cell. A cell id is <service>/<workload>/<options...>, with
// a mem=<limit> segment after the options and before c=<concurrency> when the
// cell runs under a memory limit, and a cell names the environment variable that
// turns its persistence on.
// `bench run -services s3` runs the cells and the agentic cycle of the named
// services only.
//
// Every run of a cell logs the host's load average (`uptime`, the host's and not
// the Docker VM's) beside the cell's id, since the machine a run is on is part of
// what it measures.
//
// # The SQS matrix
//
// A cell of the sqs/messaging workload is one point of these axes:
//
//	payload      256 B, 64 KiB, 1 MiB
//	queue        standard, fifo
//	shape        single (send, receive one, delete), batch (send 10, receive up
//	             to 10, delete batch) and longpoll (a receive with
//	             WaitTimeSeconds=1 that a send wakes)
//	protocol     json through aws-sdk-go-v2, query through a form post built in
//	             the load generator
//	persistence  off, and PERSIST_SQS=1 with a tmpfs at /persisted-data
//	concurrency  1, 16, 64
//
// -profile full runs all 216 cells. -profile quick runs 10: the base cell (256 B,
// standard, single, json, no persistence) at concurrency 16, 1 and 64, and at
// concurrency 16 the base cell with one axis changed at a time. Every quick cell
// is a full cell with the same id, so the two profiles compare. The persistence
// cells are left out for a target that does not persist, which is LocalStack.
//
// # The persistence-on reference
//
// LocalStack Community has no persistence, so the full profile measures the
// persistence-on cells of every service on a fourth target, localstack-persist
// (gresau/localstack-persist, pinned to an exact tag by -localstack-persist-image
// and recorded as the target's image in the result), and only those cells: no
// persistence-off cell, no startup, idle or agentic run. It gets the same
// PERSIST_* variable and the same tmpfs at /persisted-data that gostack's cell
// gets, a fresh one for every container, so each run starts with an empty data
// directory. The page holds a persistence-on cell against it and a
// persistence-off cell against LocalStack. A result from before the target has no
// such rows, and the page shows n/a for it.
//
// Both products save every 10 s by default and a cell runs 2 s, so every
// persistence-on cell runs with PERSIST_FREQUENCY=1 (persistFrequencySeconds) and
// for the whole duration, at c=1 too (a persistence-off c=1 cell ends at its
// timings, which a fast one reaches in a tenth of a second), which puts at least
// one save inside the run. The result records it in its
// settings; a result without it ran at 10. bench compare leaves out the
// persistence-on cells of two results whose frequencies differ, so the change of
// method is not reported as a regression.
//
// Each cell runs -reps times (3), each run -duration long (2s), each run
// against a container of its own, so the memory of an earlier cell does not
// carry into a later one. The result keeps, for every figure, the minimum,
// median and maximum of the runs.
//
// A worker's first cycle runs but is not timed when the worker runs another: it
// holds the cold connection and the first request of a fresh container. A
// worker that finished one cycle keeps its timings. A concurrency 1 cell with
// persistence off does not run for the duration: it ends when its slowest timed
// operation has 1,000 timings, or after 15 s. The result keeps how long its runs took (cells[].seconds) and, for
// each operation, the fewest timings of any run (min_count). A p99 is the run's
// maximum below 100 timings, so docs/benchmarks.md shows it as "max <value>" for
// a side with a run under 100, prints it plain for a side whose every run had
// 100, and counts a comparison in its p99 columns only when both sides did. A
// run that completed cycles and has no timing of an operation it did not fail
// is named in cells[].warnings and in the result's problems, and is left out of
// that operation's spread. The load generator
// runs with its collector off under a 1 GiB soft memory limit, so its own
// pauses do not land in the timings.
//
// # The S3 matrix
//
// s3.go speaks S3 over plain HTTP, path style, with a SigV4 header the services
// route on and nobody checks. It has three workloads:
//
//	s3/objects    a PutObject then a GetObject of one key a worker, at 1 KiB,
//	              64 KiB, 1 MiB and 16 MiB, at concurrency 1, 16 and 64
//	s3/listing    ListObjectsV2 over a bucket seeded with 1000 or 10000 keys,
//	              flat or with delimiter "/", at concurrency 1, 16 and 64. A cycle
//	              pages through every key, 1000 a page; each page is timed
//	s3/multipart  CreateMultipartUpload, eight 8 MiB UploadPart and
//	              CompleteMultipartUpload: a 64 MiB object, at concurrency 1 and 4
//	              (64 workers would hold 4 GiB in flight)
//
// A listing cell seeds its bucket inside the load generator's run, so the RSS and
// CPU the orchestrator reads for it include the seeding. The latencies do not.
//
// Every cell also runs with PERSIST_S3=1 and a tmpfs at /persisted-data, as the
// SQS cells do. The persistence cells are left out for LocalStack, whose
// Community image does not restore S3 under PERSISTENCE=1. The tmpfs keeps the
// disk out of the figure: a cell measures the work persistence adds, the blob
// written and renamed at request time, and the save, which syncs the blobs
// committed since the last one and writes the snapshot.
//
// -profile full runs 52 cells per image that persists, 26 on LocalStack.
// -profile quick runs 11: the 8 persistence-off cells, and the base cell of each
// workload with persistence on. The
// agentic workload is 200 cycles of create bucket, put 10 objects, list them,
// delete them, delete the bucket, at concurrency 16.
//
// # The DynamoDB matrix
//
// dynamodb.go speaks json 1.0 over plain HTTP, as s3.go speaks S3, with a SigV4
// header nobody checks. Each cell makes its table, keyed on pk and sk, and the
// items its reads need before the clock starts; each worker keeps to its own
// partition. It has five workloads:
//
//	dynamodb/item      PutItem, then GetItem of the item it wrote, at 100 B,
//	                   4 KiB and 399 KiB (the largest whole KiB inside the
//	                   400 KB item limit), at concurrency 1, 16, 64
//	dynamodb/query     Query of a partition of ten 100 B items
//	dynamodb/update    UpdateItem SET n = n + :one under attribute_exists(pk)
//	dynamodb/transact  TransactWriteItems of two 100 B Puts
//	dynamodb/stream    GetRecords of a shard holding 100 records, NEW_IMAGE,
//	                   through DynamoDB Streams, from an iterator taken before
//	                   the clock; the cell waits for every record to be readable
//	                   first, since LocalStack feeds its streams through Kinesis
//
// The last four run at 100 B and concurrency 1, 16, 64. Every cell also runs
// with PERSIST_DYNAMODB=1 and a tmpfs at /persisted-data. Each write replaces an
// item the cell already holds or adds to a number, so the state a save writes
// stays the same size; LocalStack runs no persistence cell.
//
// -profile full runs 42 cells per image that persists, 21 on LocalStack.
// -profile quick runs 6, all at concurrency 16: item at 100 B with persistence
// off and on, and query, update, transact and stream. DynamoDB has no agentic
// workload.
//
// # The large profile
//
// -profile large (`make bench-system-large`) runs one more workload,
// dynamodb/large (largetable.go), and no other profile runs it: its cells take
// minutes, and cellsFor lists it for this profile alone and lists nothing else
// there. Gostack is the only target, and the run measures its cells and nothing
// else (no startup, idle or agentic run). A cell is a container started with
// --memory and the same --memory-swap, a table with a global secondary index, and
//
//	items        25k, 50k, 100k, 300k, 1M, put with BatchWriteItem before the clock
//	             starts, from a source seeded by the item's index, so two images
//	             are given the same table
//	persistence  off, and PERSIST_DYNAMODB=1 with the directory on the container's
//	             disk (a tmpfs is charged to the limit)
//	concurrency  16 and 64
//
// An item has 10 to 30 attributes (strings, numbers, a boolean, small maps and
// lists) and a body of 100 B to 4 KiB spread evenly on a log scale, of random
// text a compressor cannot shrink. The load is 70% reads and 30% writes, one
// operation a cycle: get 35%, query 20% (table or index, a third filtered), scan
// 15% (a page of 25 from a random key, a third filtered), put 10%, update 10%,
// delete 5%, batchwrite 5% (25 puts). Each cell is a run of its own on a fresh
// container, one repetition by default in the make target, because the fill
// comes first.
//
// The memory limit is 1g. -memory (the make target's
// BENCH_LARGE_MEMORY) replaces it in every cell, as docker run --memory writes
// it (1G, 1g, 512m), at least 6m, the least docker takes; any other profile refuses
// the flag.
//
// A cell records its peak RSS (anon plus mapped file pages) and its peak usage,
// the memory its cgroup counts against the limit, page cache included. Both are
// the highest of readings taken every 100 ms, and cgroup v2 keeps no high-water
// mark of its own, so a container killed between two readings reached a little
// more than its peak shows. It records items_filled too, the items the server had
// acknowledged when the fill ended.
//
// A container the kernel OOM-killed is a failed run, and its cell has oom_killed.
// Every failed run's entry in failed_runs ends with the items its fill had put in
// and the peak RSS and peak usage it reached, so a cell whose other runs
// completed keeps them as well; a cell none of whose runs completed also holds
// them in items_filled, peak_rss_bytes and peak_usage_bytes. The kill is read
// from State.OOMKilled together with exit code 137, so a killed child process,
// such as the healthcheck, does not make a later exit one. The daemon records a
// death a moment after the load generator's connection drops, so a run whose load
// generator failed, or whose operations failed under a memory limit, waits up to
// oomSettle (5 s) for its container to stop before it reads the state
// (cellSpec.settleWait); any other run reads it once.
//
// # The KMS matrix
//
// kms.go speaks json 1.1 over plain HTTP, as s3.go speaks S3, with a SigV4
// header nobody checks. Each cell makes its key before the clock starts. It has
// three workloads:
//
//	kms/crypt    Encrypt, then Decrypt of the blob it answered, at 32 B and
//	             4 KiB, under a SYMMETRIC_DEFAULT key, at concurrency 1, 16, 64
//	kms/datakey  GenerateDataKey of an AES_256 key, at concurrency 1, 16, 64
//	kms/sign     Sign, then Verify, of a 32 B message under an RSA_2048 key
//	             (RSASSA_PSS_SHA_256) or an ECC_NIST_P256 key (ECDSA_SHA_256), at
//	             concurrency 1, 16, 64
//
// Every cell also runs with PERSIST_KMS=1 and a tmpfs at /persisted-data. None
// of these calls changes KMS's state, so those cells measure what persistence
// costs a service that is only read. LocalStack runs no persistence cell.
//
// -profile full runs 30 cells per image that persists, 15 on LocalStack.
// -profile quick runs 6: crypt at 32 B and 4 KiB, datakey, and sign with each
// spec, all at concurrency 16, and crypt at 32 B with persistence on. KMS has
// no agentic workload.
//
// # The SNS matrix
//
// sns.go speaks SNS's query protocol as a hand-built form post, with a SigV4
// header nobody checks, and SQS through the SDK. Each cell makes one topic and
// its subscribed SQS queues before the clock starts. It has one workload:
//
//	sns/publish  Publish of one message, then ReceiveMessage of one message
//	             (WaitTimeSeconds=1) and DeleteMessage of it on every
//	             subscribed queue
//
// The cycle takes off the queues what it published, so a queue holds at most
// one message a worker and the receive's latency includes the delivery's. A
// publish-only cycle would time the enqueue: SNS's lanes have no bound, so the
// deliveries would pile up for the length of the run. Every publish carries the
// message attribute kind=bench, which the filter=on policy {"kind":["bench"]}
// matches. Its axes:
//
//	subs      SQS subscribers: 1, 10, 100
//	payload   256 B and 256 KB; 256 KB is 256,000 bytes, payload=250KiB in the
//	          id, since SNS takes 262,144 bytes of message and attributes
//	topic     standard, fifo (FIFO queues, a message group per worker, a new
//	          deduplication id each publish)
//	delivery  envelope, raw (RawMessageDelivery)
//	filter    off, on
//
// The three two-valued axes are crossed at 256 B and one subscriber; 10 and
// 100 subscribers and 256 KB vary the base cell (standard, envelope, filter
// off) alone, because 256 KB to 100 queues at concurrency 64 would hold about
// 1.6 GiB of deliveries. Every cell runs at concurrency 1, 16 and 64, and with
// PERSIST_SNS=1 and a tmpfs at /persisted-data. A standard publish changes
// nothing SNS saves; a FIFO publish records its deduplication id, so the FIFO
// cells' saves grow with the topic's five-minute window. LocalStack runs no
// persistence cell.
//
// -profile full runs 66 cells per image that persists, 33 on LocalStack.
// -profile quick runs 7, all at concurrency 16: the base cell, the base cell
// with fifo, raw, filter on, 100 subscribers and 256 KB each alone, and fifo
// with persistence on. SNS has no agentic workload.
//
// # The Secrets Manager and SSM matrix
//
// secrets.go speaks json 1.1 over plain HTTP, as kms.go does, with a SigV4
// header nobody checks. Each cell makes what it reads before the clock starts.
// It has four workloads:
//
//	secretsmanager/value  PutSecretValue, then GetSecretValue, of one secret
//	                      shared by every worker, at 256 B and 64 KiB (the
//	                      65,536-byte SecretString limit)
//	ssm/parameter         PutParameter with Overwrite, then GetParameter, of a
//	                      parameter for each worker, at 256 B and 4 KiB (the
//	                      Standard tier's 4,096-character limit)
//	ssm/path              GetParametersByPath of a path of ten parameters, one
//	                      full page, at 256 B and 4 KiB a value
//	ssm/reference         GetParameter of /aws/reference/secretsmanager/<secret>,
//	                      which SSM answers through Secrets Manager's
//	                      GetSecretValue, of one secret, at 256 B and 4 KiB
//
// Every workload runs at concurrency 1, 16, 64. value and parameter also run
// with PERSIST_SECRETSMANAGER=1 or PERSIST_SSM=1 and a tmpfs at
// /persisted-data. One secret serves every worker because Secrets Manager keeps
// up to 100 versions that no label names, and one secret for each of 64 workers
// at 64 KiB would be 400 MiB of them; PutParameter keeps up to 100 versions of a
// parameter the same way, so both saves stay the size they reach after the first
// 100 writes. GetSecretValue tells persistence only when the day of
// LastAccessedDate changes, so the secret cells' saves follow the puts. path
// and reference only read, so a save never runs in them and they run with
// persistence off. LocalStack runs no persistence cell.
//
// -profile full runs 36 cells per image that persists, 24 on LocalStack.
// -profile quick runs 8, all at concurrency 16: value at 256 B and 64 KiB,
// parameter at 256 B and 4 KiB, path and reference at 256 B, and value and
// parameter at 256 B with persistence on; LocalStack runs the first 6. Neither
// service has an agentic workload.
//
// # The SES matrix
//
// ses.go speaks SES v1's query protocol as a form post, as sns.go does, with a
// SigV4 header nobody checks. The sender is verified before the clock starts.
// It has one workload:
//
//	ses/send  SendEmail of one message, then DELETE /_aws/ses?id=<MessageId>,
//	          at 256 B and 64 KiB of text body
//
// SES keeps every accepted message in memory, so the cycle removes what it
// sent and the mailbox holds one message per concurrent caller; a send-only cycle
// would hold gigabytes by the end of a 64 KiB run at concurrency 64. The 10 MB
// maximum message runs in the micro benchmarks only. Every cell runs at
// concurrency 1, 16 and 64, and with PERSIST_SES=1 and a tmpfs at
// /persisted-data: a send counts in the sending quota, which SES saves.
// LocalStack runs no persistence cell.
//
// -profile full runs 12 cells per image that persists, 6 on LocalStack.
// -profile quick runs 3, all at concurrency 16: both payloads, and 256 B with
// persistence on. SES has no agentic workload.
//
// # The mixed workload
//
// mixed.go loads seven services on one target at once, as an application does.
// It has one workload, mixed/traffic, whose workers split three to one:
//
//	steady  PutObject and GetObject of 1 KiB, PutItem and GetItem of 100 B,
//	        Encrypt of 32 B, GetParameter and GetSecretValue of 256 B, then
//	        SendMessage to the worker's queue and Publish to its topic, which
//	        delivers to that queue raw, ReceiveMessage until both are taken, and
//	        DeleteMessageBatch of them
//	churn   create a queue, a topic subscribed to it, a bucket, a table and a
//	        parameter; publish and take the delivery, put and get an object and
//	        an item, read the parameter; delete all of it. Each phase is one
//	        timed operation (churn-create, churn-use, churn-delete)
//
// Everything the steady workers use is made before the clock starts, which also
// loads every provider a target starts lazily, and the run deletes it after the
// clock stops. The cells run at concurrency 16 and 64 with persistence off: a
// cell sets one PERSIST_* variable and this one loads seven services. -profile
// full runs both, -profile quick the one at 16.
//
// # The soak profile
//
// -profile soak (`make bench-system-soak`) runs the mixed cells, then soaks the
// mixed cell at concurrency 16 (soak.go): -soak-segments segments (30) of
// -soak-segment (2m) each, back to back on one container of each target,
// gostack and LocalStack by default. Each segment is one `loadgen cell` run, a
// fresh load generator whose timings start empty, against the container the
// first segment started; the cell deletes what it made at the end of a segment,
// what failed churn cycles made included, and the segment fails when it cannot,
// so what the target holds after it is its own, save the KMS key, which can only
// be scheduled for deletion and stays pending for 7 days: one key a segment.
// The result keeps every segment
// (targets[].soaks) with its operations, cycles, memory, CPU and the time from
// the start of the soak to its end, the segments asked for (planned_segments)
// and the error that stopped the soak short (failed), and records the two flags
// in its settings. The report and the page show, for each target, the first
// segment against the last it completed and the RSS growth: the least-squares
// slope of each segment's end RSS from the end of the first segment on, in MiB
// an hour. A segment that fails ends the soak. bench compare holds no soak
// figure against the base, but compares each soak's problems from the soak
// itself: a head soak that stopped fails unless the base's stopped too, no
// later, and its operation errors fail as a cell operation's do. A soak result
// is the base of a soak result only. The profile runs no startup, idle,
// first-use or agentic measurement.
//
// # What else is measured
//
// For each target, in a container of its own:
//
//   - the time from `docker run` to the "Ready." log line, over -startup-runs
//     containers;
//   - idle memory and idle CPU over -idle, on -idle-runs containers, read from
//     the Docker Engine stats API (cgroup counters): memory is anon plus mapped
//     file pages, the resident set of the processes in the container, and CPU
//     is the change of the cumulative CPU time over the window, so a wakeup
//     that burns a microsecond still counts. The full profile does it with the
//     image HEALTHCHECK on and off (`docker run --no-healthcheck`), so the
//     difference is the cost of the check;
//   - an agentic workload: 200 cycles of create queue, 10 SendMessage,
//     receive 10, delete queue, at concurrency 16;
//   - the first use of what a service makes once per process (firstuse.go): for
//     SNS, the time from CreateTopic to the signed delivery of the first Publish
//     to an enveloped SQS subscriber, on a container that has just started. SNS
//     makes its RSA-2048 signing key on that CreateTopic, and the first delivery
//     waits for it, so the time is one key generation and a few calls. It runs
//     once a process, which no micro benchmark can time: one key generation an
//     iteration cannot reach the micro-benchmark gate's 50 iterations. Each run
//     is a container of its own (`loadgen first` times the use), -first-use-runs
//     of them a side (30), the sides alternating as startup does. The result
//     keeps the runs whole (first_use, by service), the report lists them under
//     "First use", and the compare cell is first-use/<service>, metric "first
//     use";
//   - image size.
//
// # The flags
//
// The markdown report flags three things (flags.go) and leaves every other gap to
// the tables: a gostack cell with an operation whose p50 is ten times its
// LocalStack twin's (named, with both p50s; the cell's cycle rate at a tenth of
// the twin's counts only when both run the same operations a cycle, within 10%,
// and is a note under the flags when they do not), memory
// that grows with object size (RSS above the start of the run that follows the
// payload and not the runtime warming up), and CPU over 1% of a core while idle.
//
// # The gate
//
// `bench compare -base A.json -head B.json`, or -base-dir to take the newest
// git-tracked result with the head's host fingerprint, holds head against base
// on the gostack and gostack-slim cells both files have. It exits 1 when a
// metric moved past its limit (constants in compare.go) and the ranges of its
// runs do not overlap. The latency and throughput limits are tiered by cell
// (headline.yaml; docs/standards.md, "Gate tiers", states them). The first-use
// metric is judged on its whole runs and not on their ranges: a key generation
// takes 15 to 313 ms from one run to the next,
// so the ranges of a head that generates two keys and a base that generates one
// still overlap (5 runs a side see the doubling 8% of the time, 10 or more
// almost never). It fails when its median rose past 25% and a rank-sum
// (Mann-Whitney) test of the runs puts the head past z = 2.6. Resampling 150
// measured key generations gives, at 30 runs a side, a false alarm for about
// 0.5% of pairs of equal sets (1 in 215, the order of the 1 in 252 that five
// runs a side give on disjoint ranges), a flag for about 90% of doublings and
// for about 37% of rises of 50%. A one-time cost caught nine times in ten is
// worth the minute the runs take, so the count stays. LocalStack never gates;
// its first-use time includes loading its SNS provider, so it is a reference
// and not the same work. A result carries a host
// fingerprint (OS, architecture, CPU count, Docker version, OrbStack, CPU
// model); results with different fingerprints are not compared, and compare
// says so and exits 0. The CPU model is read inside the load generator
// container (`bench cpumodel`, from /proc/cpuinfo). A result written before the
// field existed has none, so it is not compared with a result that has one.
// `bench run -compare-dir bench/results` runs the same comparison after the
// measurement. The scheduled CI run compares with the result the previous
// passing run on main kept as a workflow artifact (.github/workflows/bench-system.yml).
//
// `bench run -base-image B -base-commit C -base-out DIR` measures image B as
// the base of the one target, next to the target's own image as the head, in
// one run: each startup run, idle run and run of a cell goes base head, then
// head base, and so on (roundOrder in run.go). The count of rounds runs on across
// cells, since with one repetition a cell has one round and a count that began
// again in each cell would run the base first in all of them: with an odd -reps
// the sides take the first run of a cell in turn (the pull request workflow's 5
// does), and with an even one every cell starts with the base. It writes two
// ordinary result files, the base's in DIR and the head's in -out, for `bench
// compare`. The pull request workflow measures this way, so drift over the job
// lands on both sides.
//
// # Errors and dead targets
//
// A run is not a measurement when its target was not working. The orchestrator
// checks, after every run of a cell, idle run and agentic workload, that the
// target container is still running (`docker inspect`), and fails the run when
// it is not (errTargetDied). A cell run that fails is left out of the figures
// and named in the cell's failed_runs, so Runs counts the completed ones and a
// side never ends with fewer runs than the other without a record of it. A cell
// that has no completed run has no figures and a problem; the report lists
// every one under "Problems". An operation that reported errors, and the
// cycles of an agentic workload that errored, are recorded the same way, with
// their counts. Their runs stay in the figures.
//
// `bench compare` reads those records as a second rule beside the metric
// limits (problems.go). It fails when the head has a problem the base does not:
// an operation with errors in the head and none in the base, failed runs in a
// cell the base ran clean, a cell with no completed run where the base has
// runs, a measurement the head could not take (startup, idle, an agentic
// workload) of a kind the base did not also fail to take (the kind is the text before the first ":" of its
// line), and any of these in a cell only the head has. A head cell the base
// does not have is checked: it fails when it has a failed run, no completed
// run or operation errors, and stays under "Not compared" when clean. A base
// cell with no completed run does not hide the head's errors there: they fail
// unless the base's problem in that cell was of the same kind. A problem on
// both sides is listed and does not fail, with two exceptions: the head has
// more failed runs in a cell than the base, or its errors in a cell and
// operation are at least 10 and more than 10 times the base's (the agentic
// cycles follow the same rule). A head that errors where the base has none
// fails at one error. That is deliberate: the committed results hold 0 errors
// in over 900,000 operations, a stray error costs one rerun, and a floor would
// let a rare race through. Every row names the cell, the operation and both
// counts.
//
// A gated target, or a cell with a completed run, that the base has and the
// head lacks fails as "missing from the head", naming it. A cell or target
// missing on both sides, a target that is not gated, and a cell the head was
// not asked to measure (a different profile, a service the head's settings
// leave out, or a cell the head's own matrix no longer has, listed as "removed
// from the matrix") do not. A cell with no completed run in a result that
// predates failed_runs counts as having failed every run that result's reps
// asked for. Cells with a different number of runs are listed. A row
// of a regression or a change computed from fewer runs than the result asked
// for says so, such as "head 4 of 5 runs", because the overlap rule was sized
// for the full count. The committed results hold no operation error and no
// problem, LocalStack's included, so any problem is new. The accepted list does
// not apply to it: a run that errors is fixed, not accepted. LocalStack never
// gates.
//
// Every container the run starts is removed with `docker rm -f -v`, so the
// anonymous volume the image declares goes with it. `-out` and `-base-out` are
// compared as absolute paths with their links resolved (`/tmp/x` and
// `/private/tmp/x` are one directory), so one directory spelled two ways is
// refused.
//
// `-accepted bench/accepted.yaml` on compare, run and gate holds the regressions
// a reviewer accepted (accepted.go). An entry applies while the head's commit
// holds its commit and the base's does not; compare reads both commits from the
// result files, gate takes them as -base and -head. A held regression is listed
// under "Accepted" and does not fail.
//
// # The result file
//
// Schema 3. A cell holds its operations as a map from name to latency spread.
// loadReport converts a schema 2 file, whose cells had send, receive and delete
// fields and ids with no service, so the committed results still compare. A
// cell's failed_runs, the repetitions that did not complete, was added without
// a version bump: no field changed its meaning, and a file without it has none.
// So were a cell's peak_usage_bytes, items_filled and oom_killed, its spec's
// memory, and the memory a cell with no completed run holds in peak_rss_bytes
// from its failed runs; compare reads none of them.
package main
