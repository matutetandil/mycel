# Elasticsearch Example

Full-text search and analytics over Elasticsearch's REST API.

## What This Demonstrates

- **Search:** Full-text queries using Elasticsearch query DSL with field boosting
- **CRUD:** Index, get, update, and delete documents via REST endpoints
- **Count:** Count matching documents with filters

## Prerequisites

Start Elasticsearch:

```bash
docker run -d -p 9200:9200 -e "discovery.type=single-node" elasticsearch:8.12.0
```

Set credentials:

```bash
export ES_USER=elastic
export ES_PASSWORD=changeme
```

## Run

```bash
mycel start --config ./examples/elasticsearch
```

## Test

Index a product. The `id` is what the rest of this walkthrough refers to;
without one Elasticsearch makes up its own and the update below has nothing to
update.

```bash
curl -X POST http://localhost:3000/products \
  -H "Content-Type: application/json" \
  -d '{"id": "abc123", "name": "Wireless Mouse", "description": "Ergonomic wireless mouse", "price": 29.99}'
```

Search by keyword:

```bash
curl "http://localhost:3000/search?q=wireless"
```

Get a product by ID:

```bash
curl http://localhost:3000/products/abc123
```

Update a product:

```bash
curl -X PUT http://localhost:3000/products/abc123 \
  -H "Content-Type: application/json" \
  -d '{"price": 24.99}'
```

Delete a product:

```bash
curl -X DELETE http://localhost:3000/products/abc123
```

Count products:

```bash
curl http://localhost:3000/products/count
```

Products per category, from a price up. The step's `body` is the aggregation Elasticsearch runs, and its buckets are the step's value:

```bash
curl -X POST http://localhost:3000/products \
  -H "Content-Type: application/json" \
  -d '{"id": "kb1", "name": "Mechanical Keyboard", "category": "keyboards", "price": 89.0}'

curl "http://localhost:3000/products/by-category?min_price=20"
```

```json
{"categories": [{"key": "keyboards", "doc_count": 1}]}
```

## Operations

| Operation | Direction | Description |
|-----------|-----------|-------------|
| `search` | Read | Full-text search with query DSL |
| `get` | Read | Get document by ID |
| `count` | Read | Count matching documents |
| `aggregate` | Read | Run aggregation queries |
| `index` | Write | Create or replace a document |
| `update` | Write | Partial document update |
| `delete` | Write | Delete a document by ID |
| `bulk` | Write | Batch multiple operations |
