# Elasticsearch

Full-text search and analytics over Elasticsearch's REST API. Use it for search APIs, product catalogs, log analytics, or any scenario where you need powerful text matching, filtering, and aggregations beyond what SQL offers.

Multi-node clusters use round-robin load balancing automatically.

## Configuration

```hcl
connector "es" {
  type     = "elasticsearch"
  url      = "http://localhost:9200"
  username = env("ES_USER")
  password = env("ES_PASSWORD")
  timeout  = "30s"
}
```

| Option | Type | Default | Description |
|--------|------|---------|-------------|
| `url` | string | `"http://localhost:9200"` | Elasticsearch node URL |
| `username` | string | — | Basic auth username |
| `password` | string | — | Basic auth password |
| `timeout` | duration | `"30s"` | Request timeout |

The index is specified per-flow via the `target` attribute in flow `to` or `step` blocks.

## Operations

| Operation | Direction | Description |
|-----------|-----------|-------------|
| `search` | read | Full-text query DSL |
| `get` | read | Document by ID |
| `count` | read | Count matching documents |
| `aggregate` | read | Aggregation queries |
| `index` | write | Create or replace a document |
| `update` | write | Partial document update |
| `delete` | write | Delete by ID |
| `bulk` | write | Batch operations |

Mycel's standard query model maps to Elasticsearch: filters become `bool.must` terms, pagination maps to `size`/`from`, ordering maps to `sort`, and field selection maps to `_source` includes.

## The body of a read

On a `search` or `aggregate`, from a step or from the `to` of a read flow, `body` is the query Elasticsearch runs, sent as written:

- `"input.q"` (anything mentioning `input.` or `step.`) is evaluated, at any depth.
- A whole string `":name"` is bound to the param of that name, keeping its type, or else to the request field of that name.
- Everything else is the literal it looks like.

Without a `body`, the filters become `bool.must` terms as above.

Before 3.20.0 the body of a read never reached the connector. A search ran with no query and answered every document in the index, and an aggregation sent only `{"size": 0}`. Since a body that was never sent was never checked either, an expression in it that does not evaluate (a field the request does not have) now fails the step; on a REST source, query parameters arrive at the top level (`input.q`, not `input.query.q`).

## Aggregations

An `aggregate` answers with its aggregations: they are the step's value (`step.counts.by_category.buckets`) or the read flow's response.

```hcl
flow "products_by_category" {
  from {
    connector = "api"
    operation = "GET /products/by-category"
  }

  step "counts" {
    connector = "es"
    operation = "aggregate"
    target    = "products"
    body = {
      query = { range = { price = { gte = ":min_price" } } }
      aggs  = { by_category = { terms = { field = "category.keyword" } } }
    }
    # Always CEL, keeping the type: a number here, not the query string's text.
    cel_params = {
      min_price = "has(input.min_price) ? double(input.min_price) : 0.0"
    }
  }

  response {
    categories = "step.counts.by_category.buckets"
  }
}
```

`size` is `0` unless the body says otherwise, so no hits come back with the buckets. There is no server-side merge as in MongoDB: the buckets come back to the flow, to be returned or written somewhere else by a later step.

## Example

```hcl
# Full-text search with query DSL
flow "search_products" {
  from {
    connector = "api"
    operation = "GET /search"
  }

  step "results" {
    connector = "es"
    operation = "search"
    target    = "products"
    body = {
      "query" = {
        "multi_match" = {
          "query"  = "input.q"
          "fields" = ["name^2", "description"]
        }
      }
    }
  }

  response {
    results = "step.results"
  }
}

# Index a document
flow "index_product" {
  from {
    connector = "api"
    operation = "POST /products"
  }
  to {
    connector = "es"
    target    = "products"
    operation = "index"
  }
}
```

See the [elasticsearch example](https://github.com/matutetandil/mycel/tree/main/examples/elasticsearch) for a complete working setup.

---

> **Full configuration reference:** See [Elasticsearch](../reference/configuration.md#elasticsearch) in the Configuration Reference.
