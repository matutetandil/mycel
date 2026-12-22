package examples

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// The elasticsearch example's search and aggregation, run as published
// against a real Elasticsearch (#191).
//
// A step's body never reached the connector on a read: the search ran with
// no query and answered every document in the index, and the aggregation
// sent only {"size": 0}. Its aggregations went to a field nothing read, so
// even a correct one answered an empty list.
func TestTheElasticsearchExampleSearchesAndAggregatesWithItsBody(t *testing.T) {
	if testing.Short() {
		t.Skip("starting services")
	}
	if !reachable(t, "MYCEL_TEST_ELASTICSEARCH_URL") {
		t.Skip("MYCEL_TEST_ELASTICSEARCH_URL is not set or nothing answers there")
	}

	svc := start(t, "elasticsearch", elasticsearchEnv(t)...)
	port := svc.ports[3000]

	// What earlier runs indexed stays in the shared index, so this run's
	// products carry a word nothing before them has, and only their buckets
	// are looked at. (Prices stay small: Elasticsearch maps a JSON number
	// as a 32-bit float, which cannot tell two large ones apart.)
	word := fmt.Sprintf("zq%d", time.Now().UnixNano())
	index := func(id, name, category string, price float64) {
		status, answer := svc.run(t, fmt.Sprintf(
			`curl -X POST http://localhost:%d/products -H "Content-Type: application/json" -d '{"id":"%s","name":"%s","category":"%s","price":%f}'`,
			port, id, name, category, price))
		if status >= 300 {
			t.Fatalf("indexing answered %d: %s", status, answer)
		}
	}
	index(word+"-1", "Keyboard "+word, "keyboards-"+word, 40)
	index(word+"-2", "Keyboard "+word, "keyboards-"+word, 50)
	index(word+"-3", "Mouse", "mice-"+word, 30)
	index(word+"-4", "Cable", "cables-"+word, 5) // under the price

	// Elasticsearch makes a write searchable on its next refresh.
	var hits []map[string]interface{}
	var answer string
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		_, answer = svc.run(t, fmt.Sprintf(`curl "http://localhost:%d/search?q=%s"`, port, word))
		var body struct {
			Results []map[string]interface{} `json:"results"`
		}
		_ = json.Unmarshal([]byte(answer), &body)
		hits = body.Results
		if len(hits) >= 2 {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if len(hits) != 2 {
		t.Log(svc.tail())
		t.Fatalf("search for %s = %s, want the two keyboards: the body is the query", word, answer)
	}
	for _, hit := range hits {
		if !strings.Contains(fmt.Sprint(hit["name"]), word) {
			t.Errorf("search answered %v, which does not match", hit["name"])
		}
	}

	status, answer := svc.run(t, fmt.Sprintf(`curl "http://localhost:%d/products/by-category?min_price=20"`, port))
	if status != 200 {
		t.Log(svc.tail())
		t.Fatalf("by-category answered %d: %s", status, answer)
	}
	var body struct {
		Categories []struct {
			Key      string  `json:"key"`
			DocCount float64 `json:"doc_count"`
		} `json:"categories"`
	}
	if err := json.Unmarshal([]byte(answer), &body); err != nil {
		t.Fatalf("by-category = %s: %v", answer, err)
	}
	counts := map[string]float64{}
	for _, bucket := range body.Categories {
		counts[bucket.Key] = bucket.DocCount
	}
	_, cables := counts["cables-"+word]
	if counts["keyboards-"+word] != 2 || counts["mice-"+word] != 1 || cables {
		t.Errorf("buckets = %v, want keyboards 2 and mice 1 — the cables are under the price", counts)
	}
}
