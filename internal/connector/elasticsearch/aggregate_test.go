package elasticsearch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/matutetandil/mycel/v3/internal/connector"
)

// An aggregation answers with its aggregations (#191). They were put in
// Metadata, which neither a step nor a read flow reads, so the answer was the
// hits — none, with size 0.
func TestAnAggregationAnswersWithItsAggregations(t *testing.T) {
	var sent map[string]interface{}
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &sent)
		_, _ = w.Write([]byte(`{"hits":{"total":{"value":3},"hits":[]},
			"aggregations":{"by_category":{"buckets":[{"key":"keyboards","doc_count":2}]}}}`))
	})
	defer server.Close()
	c := newTestConnector(t, server)

	result, err := c.Read(context.Background(), connector.Query{
		Target: "products", Operation: "aggregate",
		RawQuery: map[string]interface{}{
			"aggs": map[string]interface{}{"by_category": map[string]interface{}{"terms": map[string]interface{}{"field": "category.keyword"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sent["aggs"] == nil || sent["size"] != float64(0) {
		t.Errorf("sent %v, want the aggs with size 0", sent)
	}
	if len(result.Rows) != 1 {
		t.Fatalf("rows = %v, want the aggregations as the one row", result.Rows)
	}
	buckets := result.Rows[0]["by_category"].(map[string]interface{})["buckets"].([]interface{})
	if len(buckets) != 1 {
		t.Errorf("buckets = %v", buckets)
	}
}

func TestAConnectorThatQueriesWithItsBody(t *testing.T) {
	var reader connector.Connector = New("es", &Config{}, nil)
	if r, ok := reader.(connector.BodyQueryReader); !ok || !r.QueriesWithBody() {
		t.Error("elasticsearch does not say it takes a read's body as its query")
	}
}
