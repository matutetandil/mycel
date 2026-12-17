# Aspects (AOP) Example

This example demonstrates Mycel's Aspect-Oriented Programming (AOP) feature, which allows you to apply cross-cutting concerns to flows based on pattern matching.

## What are Aspects?

Aspects are reusable behaviors that can be automatically applied to multiple flows. They're perfect for:

- **Audit logging** - Log all write operations
- **Caching** - Cache read operations automatically
- **Cache invalidation** - Clear cache after writes
- **Rate limiting** - Limit requests per second
- **Circuit breakers** - Protect against cascading failures
- **Metrics** - Collect timing/count data

## Aspect Timing (When)

- **before** - Executes before the flow
- **after** - Executes after the flow completes
- **around** - Wraps the flow (e.g., for caching)

## Pattern Matching

Aspects use glob patterns to match flow names:

```hcl
aspect "audit_writes" {
  on = ["create_*", "update_*", "delete_*"]
  # ...
}
```

Common patterns:
- `*` - All flows
- `create_*` - All create operations
- `*_user` - All operations ending with _user
- `get_product*` - All flows starting with get_product

## Running this Example

The database files are created where the service is started from, so run these
from this directory.

```bash
cd examples/aspects

# Create the tables. This example keeps its audit trail in a database of its
# own, so each is migrated by name — the migrations for each live under
# migrations/<connector>/.
mycel migrate --config . --connector db
mycel migrate --config . --connector audit_db

# Start the service
mycel start --config .

# Test GET (will be cached)
curl http://localhost:3000/products

# Test POST (will trigger audit log)
curl -X POST -H "Content-Type: application/json" \
  -d '{"name":"Widget","price":9.99}' \
  http://localhost:3000/products

# Check audit logs (in audit_logs.db)
sqlite3 audit_logs.db "SELECT flow, operation, target, affected FROM audit_logs"
```

The `request_log` aspect appends to `request_logs` in the same database on
every request, and `error_logger` appends to `error_logs` when a flow fails.
`error_logger` is `async = true`: the failed request's response does not wait
for the write, which lands a moment later.

## Files

- `config.mycel` - Service configuration
- `connectors.mycel` - Database and cache connectors
- `flows.mycel` - API flows (CRUD operations)
- `aspects.mycel` - Cross-cutting concerns

## Aspect Configuration Reference

### Action Aspect (logging, writes)

```hcl
aspect "audit_log" {
  on   = ["create_*"]
  when = "after"
  if   = "result.affected > 0"  # Conditional execution

  action {
    connector = "audit_db"
    target    = "audit_logs"
    transform {
      flow      = "_flow"
      timestamp = "now()"
    }
  }
}
```

### Cache Aspect

```hcl
aspect "cache_reads" {
  on   = ["get_*"]
  when = "around"

  cache {
    storage = "cache"
    ttl     = "10m"
    key     = "entity:${input.id}"
  }
}
```

### Invalidate Aspect

```hcl
aspect "invalidate_cache" {
  on   = ["update_*"]
  when = "after"

  invalidate {
    storage  = "cache"
    keys     = ["entity:${input.id}"]
    patterns = ["list:*"]
  }
}
```

### Rate Limit Aspect

```hcl
aspect "rate_limit" {
  on   = ["*"]
  when = "before"

  rate_limit {
    key                 = "client_ip"
    requests_per_second = 100
    burst               = 200
  }
}
```

### Circuit Breaker Aspect

```hcl
aspect "circuit_breaker" {
  on   = ["external_*"]
  when = "around"

  circuit_breaker {
    name              = "external_api"
    failure_threshold = 5
    success_threshold = 2
    timeout           = "30s"
  }
}
```

## Priority

Aspects can have priority for execution order (lower = first):

```hcl
aspect "auth_check" {
  on       = ["*"]
  when     = "before"
  priority = 1  # Runs first
}

aspect "logging" {
  on       = ["*"]
  when     = "before"
  priority = 10  # Runs second
}
```

## Available Variables

In aspect expressions (`if`, `transform`):

- `input.*` - Original request input
- `result.affected` - Rows affected (after)
- `result.data` - Result data (after)
- `error.message` - Error message (on_error)
- `error.code` - HTTP status code or 0 (on_error)
- `error.type` - Error category: `http`, `flow`, `validation`, `not_found`, `timeout`, `connection`, `auth`, `unknown` (on_error)
- `_flow` - Flow name
- `_operation` - Operation string
- `_target` - Target table/collection
- `_timestamp` - Request timestamp

## Flow Invocation from Aspects

Aspect actions can invoke flows directly instead of writing to connectors. Use `flow` instead of `connector`:

```hcl
# Internal flow (no "from" block — only invocable from aspects)
flow "send_welcome_email" {
  transform {
    to      = "input.email"
    subject = "'Welcome, ' + input.name + '!'"
    body    = "'Your account is ready.'"
  }
  to {
    connector = "mailer"
    operation = "send"
  }
}

# Aspect that invokes the flow after user creation
aspect "welcome_email" {
  when = "after"
  on   = ["create_user"]

  action {
    flow = "send_welcome_email"
    transform {
      email = "input.email"
      name  = "input.name"
    }
  }
}
```

`connector` and `flow` are mutually exclusive — each action uses one or the other.

## Error-Based Routing

Use `if` with `error.code` or `error.type` to route errors to different actions:

```hcl
# Alert on 5xx errors only
aspect "alert_server_errors" {
  when = "on_error"
  on   = ["*"]
  if   = "error.code >= 500"

  action {
    connector = "slack_alerts"
    transform {
      text = "':rotating_light: Server error in ' + _flow + ': ' + error.message"
    }
  }
}

# Log 404s to a separate table
aspect "log_not_found" {
  when = "on_error"
  on   = ["get_*"]
  if   = "error.code == 404"

  action {
    connector = "db"
    target    = "not_found_logs"
    transform {
      flow      = "_flow"
      timestamp = "now()"
    }
  }
}

# Handle timeouts differently
aspect "timeout_handler" {
  when = "on_error"
  on   = ["*"]
  if   = "error.type == 'timeout'"

  action {
    connector = "slack_alerts"
    transform {
      text = "':hourglass: Timeout in ' + _flow + ' — check external service health'"
    }
  }
}
```
