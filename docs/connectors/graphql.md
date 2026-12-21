# GraphQL

Expose a GraphQL schema (server) or query external GraphQL APIs (client). The server auto-generates a schema from your types and flows, includes a built-in GraphiQL IDE, and supports Federation v2 out of the box. The client can execute queries, mutations, and subscribe to real-time events.

## Server Configuration

```hcl
connector "api" {
  type       = "graphql"
  driver     = "server"
  port       = 4000
  endpoint   = "/graphql"
  playground = true

  cors {
    origins = ["*"]
    methods = ["GET", "POST", "OPTIONS"]
  }

  # Optional: subscriptions
  subscriptions {
    enabled             = true
    path                = "/graphql/ws"
    keep_alive_interval = "30s"
  }

  # Optional: federation (auto-enabled, override version if needed)
  federation {
    enabled = true
    version = 2
  }
}
```

### Timeouts

`read_timeout` and `write_timeout` default to `30s`, `idle_timeout` to `60s`; `"0s"` means no limit. A request still running shortly before `write_timeout` is answered with a GraphQL error instead of a closed connection, which routers retry as a transport failure:

```json
{"errors":[{"message":"request timed out","extensions":{"code":"TIMEOUT"}}]}
```

The flow's context is cancelled, so its queries stop, and a warning is logged. Set `write_timeout` to what the router in front allows, e.g. `write_timeout = "90s"`. See [Timeouts](rest.md#timeouts) in the REST connector for the details both servers share.

### Request headers

A flow reads the HTTP request's headers as `input.headers`, the way a REST flow
does: names lowercased, the first value of each. Queries, mutations and entity
(`_entities`) flows all get them, and every field of one request sees the same
ones. They never come from the operation: an argument or a variable named
`headers` cannot stand in for them.

```hcl
connector "api" {
  type           = "graphql"
  driver         = "server"
  port           = 4000
  expose_headers = ["user-agent", "cf-ipcountry", "x-request-id"]  # optional
}

flow "track_event" {
  from {
    connector = "api"
    operation = "Mutation.trackEvent"
  }
  args {
    name = "String!"
  }
  transform {
    name    = "input.name"
    country = "input.headers['cf-ipcountry'] ?? ''"
    agent   = "input.headers['user-agent'] ?? ''"
  }
  to {
    connector = "db"
    target    = "events"
  }
}
```

Without `expose_headers` every header is there, `authorization` and `cookie`
included; with it, only the ones listed (an empty list: none). Behind a router,
only the headers the router forwards reach the subgraph — see
[Federation](../advanced/federation.md).

The server can share its port with `rest` connectors, so a subgraph at `/graphql` and operational REST routes can answer on one address. See [Sharing a port](rest.md#sharing-a-port-with-graphql-or-another-rest-connector) in the REST connector.

## Client Configuration

```hcl
connector "external_gql" {
  type        = "graphql"
  driver      = "client"
  endpoint    = "https://api.example.com/graphql"
  timeout     = "30s"
  retry_count = 3

  auth {
    type  = "bearer"
    token = env("GRAPHQL_TOKEN")
  }

  # Optional: subscribe to remote events
  subscriptions {
    enabled = true
    path    = "/subscriptions"
  }

  # Optional: an endpoint signed by a private CA, or mutual TLS.
  # Applies to queries, mutations and the subscription connection.
  tls {
    ca_cert = "/certs/internal-ca.pem"
  }
}
```

The `tls` block is the [shared one](../core-concepts/connectors.md#tls): `ca_cert` to trust a private CA, `cert` and `key` for mutual TLS, `insecure_skip_verify` for development (warned about at startup). A certificate that cannot be read stops the service from starting. It belongs to the client: a GraphQL server speaks plain HTTP, so terminate TLS in front of it.

A flow fed by a remote subscription names the fields it wants with `selection`. A field typed as an object needs one, which is any field on a server with a real schema:

```hcl
flow "track_prices" {
  from {
    connector = "external_gql"
    operation = "Subscription.priceChanged"
    selection = "{ sku newPrice }"
  }
  to {
    connector = "db"
    target    = "price_history"
  }
}
```

Each event is written to the destination, like a queue message. See [Client-Side Subscriptions](../guides/real-time.md#client-side-subscriptions).

### Calling the client from a step

A step puts the GraphQL document in `operation` and its variables in `params`. The answer is the response's `data`, read from `step.<name>`:

```hcl
flow "get_thing" {
  from {
    connector = "api"
    operation = "GET /things/:id"
  }

  step "remote" {
    connector = "external_gql"
    operation = "query Q($id: ID!) { thing(id: $id) { name } }"
    params    = { id = "input.id" }
    headers   = { Store = "input.store" }
  }

  transform {
    name = "step.remote.thing.name"
  }
}
```

`query` is not the place for the document: it is raw SQL, run by the `postgres`, `mysql` and `sqlite` connectors, and `mycel validate` refuses it on a step or destination whose connector does not run SQL.

A `step`, `to` or `enrich` calling the client can add request headers of its own — `headers = { Store = "input.store" }` — evaluated per request and sent over the connector's `headers` on the same name. See [Headers per request](rest.md#headers-per-request).

## Operations

**Server (source):** `Query.fieldName`, `Mutation.fieldName`, `Subscription.fieldName`.

**Client (target):** GraphQL query/mutation strings or `Subscription.fieldName` for real-time.

## How arguments are inferred (HCL-first)

Without a schema file, the server builds each field from the flow that serves it: `returns` gives the field's type, and the field's **arguments** are inferred from what the flow reads. The rules, in order:

1. **No `returns`:** the field is published as `name(input: JSON)`, returning `[JSON]` for a query and `JSON` for a mutation. Nothing is inferred.
2. **Fields the flow reads become arguments.** Every `input.<name>` read in a step's `params` or a destination's `query_filter`, and every `:name` placeholder in a destination's `query`, becomes an optional argument `<name>`. Its type is the type of the field of the same name in the type the flow returns, and `String` when there is none:

    ```hcl
    flow "search" {
      from {
        connector = "api"
        operation = "Query.search"
      }
      returns = "User[]"
      step "rows" {
        connector = "db"
        query     = "SELECT * FROM users WHERE name LIKE :term LIMIT :page"
        params    = { term = "lower(input.term)", page = "input.page ?? 1" }
      }
    }
    ```

    publishes `search(page: String, term: String): [User!]!`. A `user` flow returning `User` and reading `:id` publishes `user(id: Float)`, because `User.id` is a `number`.
3. **A mutation with nothing read by its steps** and a `returns` that is a type (not a scalar) takes one argument, `input: <Returns>Input`, generated from the **returned** type with every field optional. `returns = "User"` on `Mutation.createUser` publishes `createUser(input: UserInput): User`. Placeholders in the destination's query do not add arguments in this case.
4. **Otherwise** — a `returns` but nothing read — the field takes `input: JSON`.

`returns` names a scalar — `String`, `Int`, `Float`, `Boolean`, `ID`, `JSON`, `Date`, `DateTime`, `Time`, or as HCL writes them, `string`, `int`, `number`, `boolean`, `id`… — or a type you declared. `User[]` means `[User!]!`, and `[User]`, `User!` and `[User!]` are written as in SDL. A type's `number` field is an `Int` when its `min` or `max` is a whole number, and a `Float` otherwise.

### What inference cannot express

What follows from those rules:

- A mutation's input object is always shaped like what it **returns**. A mutation that takes one shape and answers another — `createOrder(input: CartInput!): Order`, `ingest(events: [EventInput!]!): Boolean` — cannot be inferred.
- An argument cannot have a name of your choosing (`events`, `filter`), be a list, or be an input object other than `<Returns>Input`.
- Inferred arguments are optional, and `String` unless the returned type has a field of that name; none can be required or carry a default.

All of these are declared with an `args` block instead.

## Declaring a field's arguments (`args`)

An `args` block on the flow is the field's whole argument list: nothing is inferred for that field. Each attribute is one argument, its value a type, or an object with the type, a default and a description:

```hcl
type "Event" {
  event_id = string
  sku      = string({ required = false })
}

flow "ingest_events" {
  from {
    connector = "api"
    operation = "Mutation.ingest"
  }

  args {
    events = "Event[]"
    source = "string"
    limit  = { type = "int", default = 25, description = "Page size" }
  }

  returns = "boolean"
  # ...
}
```

publishes

```graphql
type Mutation {
  ingest(events: [EventInput!]!, limit: Int = 25, source: String): Boolean
}
```

Types are written the way `returns` is:

| Written | Published |
|---|---|
| `string`, `int`, `number` / `float`, `boolean`, `id`, `json`, `date`, `datetime`, `time` (or `String`, `Int`, `Float`, …) | that scalar, optional |
| `string!` | required |
| `Event` — a declared type | `EventInput`, generated from it |
| `Event[]` | `[EventInput!]!` |
| `[Event!]`, `[string]`, `[Event]!` | as written |

- The flow reads the arguments as `input.<name>`. An argument named `input` is the exception: its fields are read directly, `input.<field>` — the same as the `input` a mutation infers.
- A default fills the argument when the caller leaves it out, and is published with it.
- A nested declared type becomes its input too (`address = Address` in a type gives `address: AddressInput`), so GraphQL itself refuses a field the type does not declare or a value of the wrong type.
- A field declared in a schema file takes its arguments from there; `args` on it is refused (one source of truth per field). Without `returns`, a field with `args` is `[JSON]` for a query and `JSON` otherwise. `args {}` is a field that takes no arguments.
- `mycel validate` refuses `args` on a flow whose source is not a GraphQL server, a type that is neither a scalar nor declared, and a default that does not fit its type.

The fields of a generated `<Type>Input` are optional, whatever the type requires: check them with `validate { input = ... }` or a `require` block.

## How a flow's answer fits the field

A flow answers with whatever its last stage produced: a `transform` produces an object, a step with one row is flattened to that row, a step with no rows is `null`. The server fits that answer to the type the field declares, so the same flow shapes serve any field:

| Field declared as | Flow answered with | Served as |
|---|---|---|
| `[Item!]!` | a list | the list |
| `[Item!]!` | an object with **one** key holding a list — `transform { items = "as_list(step.rows).map(r, {'name': r.name})" }` | that list |
| `[Item!]!` | a single object (a one-row step) | `[object]` |
| `[Item!]!` | `null` (a step that matched nothing) | `[]` |
| `String!`, `Int!`, `Float!`, `ID!`, an enum | an object with **one** key — `transform { value = "step.page.title" }` | that key's value |
| `String!` | an object with several keys | an error naming the field and the keys |
| `Boolean!` | `{"affected": n}` or a record | whether the write happened |
| `JSON`, a custom scalar | an object | the object, untouched |
| an object type | an object | the object |

So a list field is answered by a transform with a single mapping whose value is the list, and a scalar field by a transform with a single mapping whose value is the scalar. A `mycel validate` does not check this against the schema; the request reports it. A `Subscription` field is fitted the same way: what a flow publishes to it is shaped to the field's declared type before it reaches the subscriber.

A batch field (`itemsByIds(ids: [ID!]!): [Item!]!`) can reuse the flow behind the single-item one by calling it per element from a step — see [Calling another flow](../guides/multi-step-flows.md#calling-another-flow-flow-and-for_each). The selection reaches each call, so step skipping works per element.

## A value with a default may be left out

A field of an input object, or an argument, that declares a default is optional — including when its type is non-null, which is how several servers write "not optional, but you rarely need to set it":

```graphql
input EchoInput {
  name: String!
  loud: Boolean! = false
}
```

`echo(input: {name: "hello"})` is accepted and the flow sees `input.loud` as `false`. The same holds for values sent as variables, for arguments (`page(limit: Int! = 25)`), and inside a subscription's selection. A non-null value with **no** default is still required, and a value the caller does send is never overwritten.

Earlier versions refused such a request during validation — `In field "loud": Expected "Boolean!", found null` — before any flow ran, so a faithful copy of another server's SDL rejected traffic the original accepted.

## A Subscription field declared in SDL

A `Subscription` field written in the schema file keeps what it declares — its type, its arguments, its description — and the flow whose `to` publishes to it supplies the events:

```graphql
type Subscription {
  orderPlaced(store: String! = "main"): Order
}
```

`subscription { orderPlaced { id } }` selects subfields because the field returns `Order`. A flow that sets `returns` decides the type instead, the same way it does for a query field, and a field that no schema declares is published as `JSON`.

Earlier versions read only the Query and Mutation types out of the SDL: a declared subscription field ran as `JSON` whatever it said, its arguments were dropped, and `_service { sdl }` published a contract the running schema did not implement.

## Key Features

- **Auto-schema**: Types defined in HCL become GraphQL types automatically
- **GraphiQL IDE**: Built-in when `playground = true`
- **Federation v2**: Always exposes `_service { sdl }` — no config needed. The published SDL is printed from what the service serves: the same text on every start (types, inputs and fields in name order), every enum and scalar its fields use, each entity with the fields and directives its type declares (see [Federation](../advanced/federation.md)), and no root type without fields (a service that only serves mutations publishes no `Query`). With a schema file, the file is published as written, followed by what HCL flows serve beyond it: root fields it does not declare (as `extend type Query { … }` when the file has that root) and the types only they use
- **Subscriptions**: Flow-triggered via `Subscription.name` in `to` blocks
- **Query Optimization**: Automatic field selection and step skipping. Skipping applies to a field returning an object, whose requested names are the transform's mapping names; a list field is asked for its element's fields, so every step runs
- **Concurrent resolution**: the fields of one query are resolved together rather than one after another, and two fields asking for the same thing run once

## Example

```hcl
flow "get_users" {
  from {
    connector = "api"
    operation = "Query.users"
  }
  to {
    connector = "db"
    target    = "users"
  }
}

flow "create_user" {
  from {
    connector = "api"
    operation = "Mutation.createUser"
  }
  to {
    connector = "db"
    target    = "users"
  }
}

# Subscription triggered by queue
flow "order_updates" {
  from {
    connector = "rabbit"
    operation = "order.updated"
  }
  to {
    connector = "api"
    operation = "Subscription.orderUpdated"
    filter    = "input.user_id == context.connection_params.userId"
  }
}
```

See the [graphql example](https://github.com/matutetandil/mycel/tree/main/examples/graphql), [graphql-federation example](https://github.com/matutetandil/mycel/tree/main/examples/graphql-federation), and [graphql-optimization example](https://github.com/matutetandil/mycel/tree/main/examples/graphql-optimization) for complete setups.

---

> **Full configuration reference:** See [GraphQL](../reference/configuration.md#graphql) in the Configuration Reference.
