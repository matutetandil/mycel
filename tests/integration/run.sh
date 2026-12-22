#!/bin/bash
# Master integration test runner
# Usage: bash run.sh [--keep] [--skip-build] [--sequential] [test-name...]
#   --keep        Don't tear down services after tests
#   --skip-build  Skip docker compose build
#   --sequential  Run tests one by one (default: parallel)
#   test-name     Run only specific test(s), e.g. "postgres graphql"

set -uo pipefail

cd "$(dirname "$0")"

KEEP=false
SKIP_BUILD=false
SEQUENTIAL=false
SPECIFIC_TESTS=()

for arg in "$@"; do
  case "$arg" in
    --keep) KEEP=true ;;
    --skip-build) SKIP_BUILD=true ;;
    --sequential) SEQUENTIAL=true ;;
    *) SPECIFIC_TESTS+=("$arg") ;;
  esac
done

# Colors
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
CYAN='\033[0;36m'
DIM='\033[2m'
NC='\033[0m'

TOTAL_PASS=0
TOTAL_FAIL=0
FAILED_SUITES=()

# Always clean up on exit (Ctrl+C, errors, etc.) unless --keep
cleanup() {
  if ! $KEEP; then
    echo ""
    echo "Cleaning up..."
    docker compose down -v 2>&1 | tail -3
  fi
  # Clean up temp dir
  [[ -n "${TMPDIR_TESTS:-}" ]] && rm -rf "$TMPDIR_TESTS"
}
trap cleanup EXIT

echo "======================================"
echo "  Mycel Integration Test Suite"
echo "======================================"
echo ""

# ---------------------------------------------------------------------------
# Port auto-configuration: scan required ports and remap if busy
# ---------------------------------------------------------------------------
find_available_port() {
  local port=$1
  while lsof -i :"$port" -sTCP:LISTEN >/dev/null 2>&1; do
    ((port++))
  done
  echo "$port"
}

# VAR_NAME:DEFAULT_PORT pairs (only ports exposed to host)
# Infrastructure services (postgres, mysql, redis, etc.) use Docker internal
# networking and don't need host ports.
PORT_DEFS=(
  PORT_REST:3000
  PORT_GQL:4000
  PORT_SOAP:8081
  PORT_GRPC:50051
  PORT_ADMIN:9090
  PORT_COSMO:5000
  PORT_MOCK:8888
  PORT_MOCK_TLS:8443
  PORT_RABBIT:5672
  PORT_AUTH:3003
  PORT_WORKFLOW:9101
  PORT_PG:55432
  PORT_MYSQL:33306
  PORT_MONGO:37017
  PORT_MINIO:39000
  PORT_KAFKA:29092
  PORT_KAFKA_SASL:29094
  PORT_ES:39200
  PORT_REDIS:36379
  PORT_REDIS_SENTINEL:36380
  PORT_MQTT:31883
  PORT_SFTP:32222
  PORT_SSH_EXEC:32223
)

echo "Checking ports..."
REMAPPED=0
for entry in "${PORT_DEFS[@]}"; do
  var="${entry%%:*}"
  default="${entry##*:}"
  actual=$(find_available_port "$default")
  export "$var=$actual"
  if [[ "$actual" != "$default" ]]; then
    echo -e "  ${YELLOW}:$default busy → remapped to :$actual ($var)${NC}"
    ((REMAPPED++))
  fi
done

if [[ $REMAPPED -eq 0 ]]; then
  echo -e "  ${GREEN}All ports available${NC}"
else
  echo -e "  ${CYAN}$REMAPPED port(s) remapped${NC}"
fi
echo ""

# The exec connector signs in with a key; see the script.
bash scripts/ssh-keypair.sh

# The push connector needs a service account to sign with; see the script.
if [ -z "${FCM_SERVICE_ACCOUNT:-}" ]; then
  export FCM_SERVICE_ACCOUNT=$(bash scripts/fcm-service-account.sh)
fi

# Step 1: Start services
echo "Starting services..."
BUILD_FLAG=""
if ! $SKIP_BUILD; then
  BUILD_FLAG="--build"
fi
docker compose up -d $BUILD_FLAG --wait 2>&1 | tail -5

# Step 2: Wait for services
echo ""
bash scripts/wait-for-services.sh 120
echo ""

# Step 3: Determine which tests to run
if [[ ${#SPECIFIC_TESTS[@]} -gt 0 ]]; then
  TEST_FILES=()
  for name in "${SPECIFIC_TESTS[@]}"; do
    TEST_FILES+=("scripts/test-${name}.sh")
  done
else
  TEST_FILES=(
    scripts/test-health.sh
    scripts/test-metrics.sh
    scripts/test-postgres.sh
    scripts/test-mysql.sh
    scripts/test-mongodb.sh
    scripts/test-sqlite.sh
    scripts/test-graphql.sh
    scripts/test-grpc.sh
    scripts/test-soap.sh
    scripts/test-cache.sh
    scripts/test-rabbitmq.sh
    scripts/test-rabbitmq-strict-declare.sh
    scripts/test-kafka.sh
    scripts/test-elasticsearch.sh
    scripts/test-s3.sh
    scripts/test-files.sh
    scripts/test-http-client.sh
    scripts/test-transforms.sh
    scripts/test-validation.sh
    scripts/test-steps.sh
    scripts/test-error-handling.sh
    scripts/test-rate-limit.sh
    scripts/test-notifications.sh
    scripts/test-exec.sh
    scripts/test-filter.sh
    scripts/test-accept.sh
    scripts/test-mqtt.sh
    scripts/test-redis-pubsub.sh
    scripts/test-ftp.sh
    scripts/test-federation.sh
    scripts/test-aspects.sh
    scripts/test-security.sh
    scripts/test-auth.sh
    scripts/test-auth-storage.sh
    scripts/test-workflow.sh
    scripts/test-state-machine.sh
    scripts/test-requeue.sh
    scripts/test-functions.sh
    scripts/test-profiles.sh
    scripts/test-plugin.sh
    scripts/test-plugin-connector.sh
    scripts/test-sanitizer.sh
    scripts/test-new-features.sh
    scripts/test-fanout.sh
    scripts/test-dedupe.sh
    scripts/test-reusable-blocks.sh
  )
fi

# ---------------------------------------------------------------------------
# Helper: parse pass/fail counts from test output
# ---------------------------------------------------------------------------
parse_results() {
  local output="$1"
  pass=$(echo "$output" | grep "Results:" | sed -n 's/.*\([0-9][0-9]*\) passed.*/\1/p')
  fail=$(echo "$output" | grep "Results:" | sed -n 's/.*\([0-9][0-9]*\) failed.*/\1/p')
  pass=${pass:-0}
  fail=${fail:-0}

  TOTAL_PASS=$((TOTAL_PASS + pass))
  TOTAL_FAIL=$((TOTAL_FAIL + fail))

  if [[ "$fail" -gt 0 ]]; then
    local suite_name
    suite_name=$(basename "$2" .sh | sed 's/test-//')
    FAILED_SUITES+=("$suite_name")
  fi
}

# ---------------------------------------------------------------------------
# Step 4: Run tests
# ---------------------------------------------------------------------------
if $SEQUENTIAL; then
  # Sequential mode: run one by one (original behavior)
  for test_file in "${TEST_FILES[@]}"; do
    if [[ ! -f "$test_file" ]]; then
      echo -e "${YELLOW}warning: $test_file not found, skipping${NC}"
      continue
    fi

    echo "--------------------------------------"
    output=$(bash "$test_file" 2>&1)
    echo "$output"
    parse_results "$output" "$test_file"
  done
else
  # Parallel mode (default)
  # Tests are split into three phases:
  #   Phase 1 — parallel:    all independent tests
  #   Phase 2 — sequential:  mock-dependent tests (share mock_clear)
  #   Phase 3 — solo:        rate-limit (triggers 429 server-wide)
  TMPDIR_TESTS=$(mktemp -d)
  START_TIME=$(date +%s)

  PREFLIGHT_FILES=()
  PARALLEL_FILES=()
  MOCK_FILES=()
  SOLO_FILES=()
  ALL_NAMES_ORDERED=()

  for test_file in "${TEST_FILES[@]}"; do
    name=$(basename "$test_file" .sh | sed 's/test-//')
    ALL_NAMES_ORDERED+=("$name")

    if [[ ! -f "$test_file" ]]; then
      echo -e "${YELLOW}warning: $test_file not found, skipping${NC}"
      continue
    fi

    case "$name" in
      health|metrics)
        PREFLIGHT_FILES+=("$test_file")
        ;;
      rate-limit)
        SOLO_FILES+=("$test_file")
        ;;
      http-client|notifications|dedupe|reusable-blocks)
        MOCK_FILES+=("$test_file")
        ;;
      *)
        PARALLEL_FILES+=("$test_file")
        ;;
    esac
  done

  # Phase 1: Preflight — health/metrics run first on a clean server
  for test_file in "${PREFLIGHT_FILES[@]+"${PREFLIGHT_FILES[@]}"}"; do
    name=$(basename "$test_file" .sh | sed 's/test-//')
    echo "--------------------------------------"
    output=$(bash "$test_file" 2>&1)
    echo "$output"
    parse_results "$output" "$test_file"
  done

  # Phase 2: Parallel — all independent tests + mock group
  PIDS=()

  for test_file in "${PARALLEL_FILES[@]+"${PARALLEL_FILES[@]}"}"; do
    name=$(basename "$test_file" .sh | sed 's/test-//')
    bash "$test_file" > "$TMPDIR_TESTS/$name.out" 2>&1 &
    PIDS+=($!)
  done

  # Mock-dependent tests run sequentially within a single background job
  if [[ ${#MOCK_FILES[@]} -gt 0 ]]; then
    (
      for test_file in "${MOCK_FILES[@]}"; do
        name=$(basename "$test_file" .sh | sed 's/test-//')
        bash "$test_file" > "$TMPDIR_TESTS/$name.out" 2>&1
      done
    ) &
    PIDS+=($!)
  fi

  PARALLEL_COUNT=$(( ${#PARALLEL_FILES[@]} + ${#MOCK_FILES[@]} ))
  echo -e "${CYAN}Running $PARALLEL_COUNT test suites in parallel...${NC}"

  # Wait for all parallel tests
  for pid in "${PIDS[@]+"${PIDS[@]}"}"; do
    wait "$pid" 2>/dev/null
  done

  PHASE1_TIME=$(( $(date +%s) - START_TIME ))

  # Display parallel results in original order
  for name in "${ALL_NAMES_ORDERED[@]}"; do
    # Skip tests already displayed (preflight) or deferred (solo)
    [[ "$name" == "health" || "$name" == "metrics" || "$name" == "rate-limit" ]] && continue
    [[ -f "$TMPDIR_TESTS/$name.out" ]] || continue

    echo "--------------------------------------"
    output=$(cat "$TMPDIR_TESTS/$name.out")
    echo "$output"
    parse_results "$output" "test-$name.sh"
  done

  # Phase 3: Solo — rate-limit must run alone (triggers 429 server-wide)
  for test_file in "${SOLO_FILES[@]+"${SOLO_FILES[@]}"}"; do
    echo "--------------------------------------"
    output=$(bash "$test_file" 2>&1)
    echo "$output"
    parse_results "$output" "$test_file"
  done

  TOTAL_TIME=$(( $(date +%s) - START_TIME ))
fi

# Step 4b: Go tests that need infrastructure
#
# Some test files skip themselves unless a broker or a database is reachable —
# reconnecting after a dropped connection, the strict queue declare, and the
# SQL auth stores, which speak Postgres and MySQL rather than anything a unit
# test can stand up. Nothing ever ran them: not CI, and not a developer unless
# they happened to have the infrastructure up. The stack is right here, so they
# run here, and skipping counts as a failure — a test that never runs is not a
# test.
if command -v go > /dev/null 2>&1; then
  echo "--------------------------------------"
  echo "=== Go tests that need infrastructure ==="

  run_go_tests() {
    local label="$1" pkg="$2" pattern="$3"
    local out
    if out=$(cd ../.. && \
        MYCEL_TEST_RABBITMQ_URL="amqp://guest:guest@localhost:${PORT_RABBIT}/" \
        MYCEL_TEST_POSTGRES_DSN="postgres://mycel:mycel@127.0.0.1:${PORT_PG}/mycel_test?sslmode=disable" \
        MYCEL_TEST_MYSQL_DSN="mycel:mycel@tcp(127.0.0.1:${PORT_MYSQL})/mycel_test?parseTime=true" \
        MYCEL_TEST_MONGO_URI="mongodb://mongo:mycel@127.0.0.1:${PORT_MONGO}/mycel_test?authSource=admin" \
        MYCEL_TEST_S3_ENDPOINT="http://127.0.0.1:${PORT_MINIO}" \
        MYCEL_TEST_KAFKA_BROKERS="localhost:${PORT_KAFKA}" \
        MYCEL_TEST_KAFKA_SASL_BROKERS="localhost:${PORT_KAFKA_SASL}" \
        MYCEL_TEST_ELASTICSEARCH_URL="http://127.0.0.1:${PORT_ES}" \
        MYCEL_TEST_REDIS_URL="redis://127.0.0.1:${PORT_REDIS}" \
        MYCEL_TEST_REDIS_SENTINEL="127.0.0.1:${PORT_REDIS_SENTINEL}" \
        MYCEL_TEST_MQTT_BROKER="tcp://127.0.0.1:${PORT_MQTT}" \
        MYCEL_TEST_SFTP_ADDR="127.0.0.1:${PORT_SFTP}" \
        MYCEL_TEST_SSH_ADDR="127.0.0.1:${PORT_SSH_EXEC}" \
        MYCEL_TEST_TLS_URL="https://localhost:${PORT_MOCK_TLS}" \
        MYCEL_TEST_TLS_CA_URL="http://localhost:${PORT_MOCK}/ca.pem" \
        go test "$pkg" -run "$pattern" -count=1 -v 2>&1); then
      if echo "$out" | grep -q -- "--- SKIP"; then
        echo "  ✗ $label skipped itself"
        echo "$out" | grep -A 1 -- "--- SKIP" | head -6
        TOTAL_FAIL=$((TOTAL_FAIL + 1))
        FAILED_SUITES+=("$label")
      else
        echo "  ✓ $label"
        TOTAL_PASS=$((TOTAL_PASS + 1))
      fi
    else
      echo "$out" | tail -20
      echo "  ✗ $label"
      TOTAL_FAIL=$((TOTAL_FAIL + 1))
      FAILED_SUITES+=("$label")
    fi
  }

  run_go_tests "rabbitmq reconnect and strict declare" \
    ./internal/connector/mq/rabbitmq/ 'Integration|ResumesAfterConnectionDrop'
  # Whether a publish means the broker has the message is the broker's answer
  # to give; a mock asserting we called a method proves nothing about it.
  run_go_tests "rabbitmq publisher confirms" \
    ./internal/connector/mq/rabbitmq/ 'ConfirmedPublish|UnconfirmedPublish|FlowPublishingWith'
  # How long a publish waits, and whether an offset moves before the flow has
  # done its work: both are the broker's answer, not a mock's.
  run_go_tests "kafka producer latency and offset commits" \
    ./internal/connector/mq/kafka/ 'SinglePublishDoesNot|LongerLingerIs|OffsetMoves|OffsetStays'
  run_go_tests "auth stores against postgres and mysql" \
    ./internal/auth/ 'AccountsInPostgres|AccountsInMySQL|SessionsInMySQL|RevokedTokensInMySQL'
  run_go_tests "reading and writing against postgres" \
    ./internal/connector/database/postgres/ 'PostgresRoundTrip|CastIsNotAParameter|PostgresRollupMergesTheDay'
  run_go_tests "reading and writing against mysql" \
    ./internal/connector/database/mysql/ 'MySQLRoundTrip|WriteWithItsOwnSQL|MySQLRollupMergesTheDay'
  run_go_tests "a redis queue goes where its url says" \
    ./internal/connector/mq/ 'RedisURLIsWhere'
  run_go_tests "a rabbitmq dead letter queue" \
    ./internal/connector/mq/rabbitmq/ 'RejectedMessage|BatchIsPublished'
  run_go_tests "publishing and receiving over redis" \
    ./internal/connector/mq/redis/ 'PublishedMessage|PatternSubscription|ClosedConnector'
  # A broker that authenticates, so the sasl block is presented to something
  # that checks it rather than merely built into a mechanism.
  run_go_tests "kafka sasl: the right credentials, and the wrong ones" \
    ./internal/connector/mq/kafka/ 'Credentials|WrongPassword|ConsumerPresentsItsCredentials'
  # A call that succeeds with a certificate authority named proves nothing
  # unless the same call without one fails, so the pair is asserted together —
  # and the failing half is one the README harness is told to leave alone.
  run_go_tests "the tls example trusts only what it was told" \
    ./internal/examples/ 'TLSExampleTrustsOnly'
  # HTTP in, Kafka out, Kafka in, database out. The consumer between the two
  # halves runs on its own schedule, so the round trip needs a wait the README
  # can only describe.
  run_go_tests "the kafka example goes all the way round" \
    ./internal/examples/ 'KafkaExampleGoesAllTheWayRound'
  run_go_tests "files over sftp" \
    ./internal/connector/ftp/ 'FileGoesUp|PlainFile|DirectoryIsMade'
  run_go_tests "postgres read replicas" \
    ./internal/connector/database/postgres/ 'ReadGoesToThe|ReplicaThatCannotBeReached'
  run_go_tests "mysql read replicas" \
    ./internal/connector/database/mysql/ 'ReadGoesToThe|ReplicaThatCannotBeReached'
  run_go_tests "mongodb write operations" \
    ./internal/connector/database/mongodb/ 'SeveralDocuments|UpdateChanges|ReplacingADocument|DeletingTakes|OperationNobody|AggregatingAnswers'
  # Aggregation pipelines from a flow (#190): a rollup merged into its
  # summary, rows answered, and a stage the server refuses.
  run_go_tests "mongodb aggregation pipelines" \
    ./internal/connector/database/mongodb/ 'DailyRollupMergesIntoItsSummary|PipelineWithoutMergeAnswers|PipelineTheServerRefuses'
  # Resolving the record that is already there, and letting the store expire
  # it: both need a server, and the TTL index is created against a real one.
  run_go_tests "mongodb conflict resolution and expiry" \
    ./internal/connector/database/mongodb/ 'LastPayloadPerKey|UpdateMergesAndReplace|SkipKeepsWhatIsStored|ConflictKeyOfSeveralFields|MissingConflictKeyField|UnknownConflictPolicy|TTLIsEnforcedByTheStore|EveryWriteCarriesItsOwnDeadline|ConcurrentWritesOfOneKey|UniqueIndexTheOperatorCreated|ConflictingIndexOrDuplicates'
  run_go_tests "s3 objects and signed links" \
    ./internal/connector/s3/ 'ObjectComesBack|AskingWhetherAnObject|CopyingLeavesBoth|DeletingAnObject|SignedLink|OperationNobody|ListingAPrefix|AStepCanWrite'
  # Logical replication is a mode of the server, not something a library can
  # stand up, so the whole CDC path below the decoding only runs here.
  run_go_tests "cdc against postgres logical replication" \
    ./internal/connector/cdc/ 'ChangesToARealTable|StreamPicksUpWhereItLeftOff'

  # The examples that want a broker or a database server, started and driven the
  # way their READMEs say to. The self-contained ones run in the ordinary test
  # suite; these are the rest, and nothing had ever run them.
  run_go_tests "examples that need infrastructure" \
    ./internal/examples/ 'TestTheExamplesThatNeedInfrastructureWorkWhenFollowed'

  # The mongodb example's rollup (#190): its schedule shortened and its window
  # moved to today, the two knobs it exposes, so the merge is seen happening.
  run_go_tests "the mongodb rollup example summarises the day" \
    ./internal/examples/ 'TestTheMongoRollupExampleSummarisesTheDay'

  # The elasticsearch example's search and aggregation (#191): a read step's
  # body is the query, and an aggregation answers with its buckets.
  run_go_tests "the elasticsearch example searches and aggregates with its body" \
    ./internal/examples/ 'TestTheElasticsearchExampleSearchesAndAggregatesWithItsBody'

  # The CDC example has no commands to run — it is a source. So the row is
  # written to the database it watches and the event it should have become is
  # looked for.
  run_go_tests "the cdc example turns a change into an event" \
    ./internal/examples/ 'TestTheCDCExampleTurnsAChangeIntoAnEvent'
fi

# Step 5: Summary
echo ""
echo "======================================"
echo "  FINAL RESULTS"
echo "======================================"
echo -e "  Passed: ${GREEN}${TOTAL_PASS}${NC}"
echo -e "  Failed: ${RED}${TOTAL_FAIL}${NC}"

if [[ ${#FAILED_SUITES[@]} -gt 0 ]]; then
  echo -e "  Failed suites: ${RED}${FAILED_SUITES[*]}${NC}"
fi

if ! $SEQUENTIAL && [[ -n "${TOTAL_TIME:-}" ]]; then
  echo -e "  ${DIM}Parallel: ${PHASE1_TIME}s  |  Total: ${TOTAL_TIME}s${NC}"
fi

echo "======================================"

exit "$TOTAL_FAIL"
