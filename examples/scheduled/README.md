# Scheduled Jobs Example

Demonstrates scheduled (cron) flows running alongside a REST API in a single Mycel service.

## What This Example Does

- Runs four scheduled jobs on different schedules
- Exposes a REST API on port 3000 to query job results
- Stores all data in a local SQLite database
- Shows that scheduled flows and API flows coexist naturally

### Scheduled Jobs

| Flow | Schedule | Description |
|------|----------|-------------|
| `cleanup_old_logs` | Daily at 3:00 AM | Deletes log entries older than 30 days |
| `health_ping` | Every 5 minutes | Inserts a heartbeat record |
| `weekly_report` | Mondays at 9:00 AM | Queries log stats and writes a report row |
| `log_rollup` | Every 5 minutes | Counts today's logs per level into `daily_log_stats`, in the database (`INSERT ... SELECT ... ON CONFLICT`) |

## Quick Start

The database file is created where the service is started from, so run these
from this directory.

```bash
cd examples/scheduled

# Create the tables. Nothing creates them for you, and every endpoint
# answers 500 without them.
mycel migrate --config .

mycel start --config .
```

## Verify It Works

### 1. Wait for a heartbeat (up to 5 minutes)

```bash
curl http://localhost:3000/heartbeats
```

Expected response:
```json
[{"id":1,"service":"scheduled-jobs-service","status":"alive","created_at":"2026-03-09T12:00:00Z"}]
```

### 2. Check reports (after Monday 9 AM)

```bash
curl http://localhost:3000/reports
```

### 3. Check logs

```bash
curl http://localhost:3000/logs
```

### 4. Record logs and watch the rollup count them (up to 5 minutes)

```bash
curl -X POST http://localhost:3000/logs \
  -H "Content-Type: application/json" \
  -d '{"message": "disk almost full", "level": "error"}'

curl http://localhost:3000/stats/logs
```

Once `log_rollup` has run:

```json
[{"day":"2026-12-22","level":"error","n":1}]
```

The database does the counting, and the upsert replaces the day's row on every run instead of adding to it. Its window is computed in `cel_params`, which are always CEL and keep their type: a scheduled flow has no input, so in `params` the window would be the text of the expression. The `lock` keeps two replicas from running it at once (give it a `redis` storage when there is more than one).

## File Structure

```
scheduled/
├── config.mycel  # Service name and version
├── connectors/
│   ├── api.mycel     # REST API on port 3000
│   └── sqlite.mycel  # SQLite database connection
├── flows/
│   ├── scheduled.mycel  # Three scheduled jobs (cron flows)
│   └── api.mycel        # REST endpoints to query results
└── data/
    └── app.db  # SQLite database file (created automatically)
```

## Configuration Explained

### Scheduled Flows (`flows/scheduled.mycel`)

The `when` attribute turns a flow into a scheduled job. No `from` block is needed -- the scheduler triggers the flow automatically.

**Cron expression** -- standard 5-field format (minute hour day-of-month month day-of-week):

```hcl
flow "cleanup_old_logs" {
  when = "0 3 * * *"    # 3:00 AM every day

  to {
    connector = "sqlite"
    target    = "logs"
    operation = "DELETE"
    filter    = "created_at < datetime('now', '-30 days')"
  }
}
```

**Interval shorthand** -- runs on a fixed interval:

```hcl
flow "health_ping" {
  when = "@every 5m"    # Every 5 minutes

  transform {
    service = "scheduled-jobs-service"
    status  = "alive"
  }

  to {
    connector = "sqlite"
    target    = "heartbeats"
  }
}
```

**Steps in scheduled flows** -- use `step` blocks for multi-stage jobs:

```hcl
flow "weekly_report" {
  when = "0 9 * * 1"   # Monday at 9:00 AM

  step "get_stats" {
    connector = "sqlite"
    target    = "logs"
    operation = "SELECT count(*) as total_logs, ..."
  }

  to {
    connector = "sqlite"
    target    = "reports"
  }
}
```

### Supported Schedule Formats

| Format | Example | Description |
|--------|---------|-------------|
| Cron (5-field) | `"0 3 * * *"` | min hour dom month dow |
| `@hourly` | `"@hourly"` | Every hour at minute 0 |
| `@daily` | `"@daily"` | Every day at midnight |
| `@weekly` | `"@weekly"` | Every Sunday at midnight |
| `@monthly` | `"@monthly"` | First day of month at midnight |
| `@yearly` | `"@yearly"` | January 1st at midnight |
| Interval | `"@every 5m"` | Fixed interval (s, m, h) |

## What You Should See in Logs

When the service starts:
```
INFO  Starting service: scheduled-jobs-service
INFO  Loaded 2 connectors: api, sqlite
INFO  Registered 6 flows: cleanup_old_logs, health_ping, weekly_report, get_logs, get_heartbeats, get_reports
INFO  Scheduled: cleanup_old_logs (0 3 * * *)
INFO  Scheduled: health_ping (@every 5m)
INFO  Scheduled: weekly_report (0 9 * * 1)
INFO  REST server listening on :3000
```

Every 5 minutes:
```
INFO  Scheduled flow triggered: health_ping
INFO  health_ping → sqlite:heartbeats (INSERT)
```

## Next Steps

- Add error handling with retries: See [docs/ERROR_HANDLING.md](../../docs/ERROR_HANDLING.md)
- Send notifications on failure: See [examples/notifications](../notifications)
- Add transforms to enrich data: See [docs/CONCEPTS.md](../../docs/CONCEPTS.md#transforms)
