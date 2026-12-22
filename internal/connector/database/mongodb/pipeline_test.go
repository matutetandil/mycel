package mongodb

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"

	"github.com/matutetandil/mycel/v3/internal/connector"
)

// Aggregation pipelines from a flow (#190).

func TestAPipelineBecomesOrderedStages(t *testing.T) {
	// No server needed: what goes over the wire. The stages keep the order
	// of the list, and a $sort written as a list keeps its fields' order —
	// a map would have sorted them alphabetically and sorted by the wrong
	// field first, silently.
	pipeline, err := toBSONPipeline([]map[string]interface{}{
		{"$match": map[string]interface{}{"store": "nz"}},
		{"$sort": []interface{}{
			map[string]interface{}{"n": int64(-1)},
			map[string]interface{}{"_id": int64(1)},
		}},
		{"$limit": int64(10)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pipeline) != 3 || pipeline[0][0].Key != "$match" || pipeline[1][0].Key != "$sort" || pipeline[2][0].Key != "$limit" {
		t.Fatalf("stages = %v, want $match, $sort, $limit in that order", pipeline)
	}
	sort, ok := pipeline[1][0].Value.(bson.D)
	if !ok || len(sort) != 2 || sort[0].Key != "n" || sort[1].Key != "_id" {
		t.Errorf("$sort = %#v, want n then _id", pipeline[1][0].Value)
	}
	if _, ok := pipeline[0][0].Value.(bson.D); !ok {
		t.Errorf("$match = %T, want a document", pipeline[0][0].Value)
	}
}

func TestAPipelineIsEncodedTheSameWayEveryTime(t *testing.T) {
	// MongoDB compares an embedded _id field by field, in order. Written
	// from a Go map the order changed from run to run, so a $merge on a
	// $group _id of several fields inserted the day again instead of
	// replacing it.
	stages := []map[string]interface{}{
		{"$group": map[string]interface{}{
			"_id": map[string]interface{}{"day": "$day", "store": "$store", "page": "$page", "event": "$event"},
			"n":   map[string]interface{}{"$sum": int64(1)},
		}},
	}
	var first []byte
	for i := 0; i < 50; i++ {
		pipeline, err := toBSONPipeline(stages)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := bson.Marshal(pipeline[0])
		if err != nil {
			t.Fatal(err)
		}
		if first == nil {
			first = encoded
			continue
		}
		if string(encoded) != string(first) {
			t.Fatalf("encoding %d differs from the first: the order of a document's fields is not stable", i+1)
		}
	}
}

func TestAPipelineSortOnSeveralFieldsAsAMapIsRefused(t *testing.T) {
	_, err := toBSONPipeline([]map[string]interface{}{
		{"$sort": map[string]interface{}{"n": -1, "_id": 1}},
	})
	if err == nil {
		t.Fatal("a $sort whose order a map cannot keep was accepted")
	}
}

func TestADailyRollupMergesIntoItsSummary(t *testing.T) {
	// The issue's case against a real server: yesterday's events, grouped
	// by store and event, merged into a summary collection. The window is
	// bound as time.Time, which is what the runtime hands over for a CEL
	// timestamp — and it matches only because it arrives as a BSON date.
	c := liveMongo(t)
	events := collection(t)
	summary := events + "_daily"
	ctx := context.Background()

	day := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	docs := []interface{}{}
	add := func(at time.Time, store, event string) {
		docs = append(docs, map[string]interface{}{"received_at": at, "store": store, "event": event})
	}
	add(day.Add(1*time.Hour), "nz", "view")
	add(day.Add(2*time.Hour), "nz", "view")
	add(day.Add(3*time.Hour), "nz", "click")
	add(day.Add(4*time.Hour), "au", "view")
	add(day.Add(-1*time.Hour), "nz", "view") // the day before
	add(day.Add(25*time.Hour), "nz", "view") // the day after
	if _, err := c.Write(ctx, &connector.Data{Target: events, Operation: "INSERT_MANY",
		Params: map[string]interface{}{"documents": docs}}); err != nil {
		t.Fatalf("INSERT_MANY: %v", err)
	}

	pipeline := func(since time.Time) []map[string]interface{} {
		return []map[string]interface{}{
			{"$match": map[string]interface{}{"received_at": map[string]interface{}{
				"$gte": since, "$lt": since.Add(24 * time.Hour),
			}}},
			{"$group": map[string]interface{}{
				"_id": map[string]interface{}{"store": "$store", "event": "$event"},
				"n":   map[string]interface{}{"$sum": int64(1)},
			}},
			{"$merge": map[string]interface{}{"into": summary, "on": "_id", "whenMatched": "replace"}},
		}
	}

	result, err := c.Read(ctx, connector.Query{Target: events, Pipeline: pipeline(day)})
	if err != nil {
		t.Fatalf("rollup: %v", err)
	}
	if len(result.Rows) != 0 {
		t.Errorf("a pipeline ending in $merge answered %d rows, want none", len(result.Rows))
	}

	// Run it again, several times: replace, not duplicate. The _id has two
	// fields, and an order that changed between runs made a new document.
	for i := 0; i < 5; i++ {
		if _, err := c.Read(ctx, connector.Query{Target: events, Pipeline: pipeline(day)}); err != nil {
			t.Fatalf("rollup run %d: %v", i+2, err)
		}
	}

	stored, err := c.Read(ctx, connector.Query{Target: summary})
	if err != nil {
		t.Fatalf("reading the summary: %v", err)
	}
	counts := map[string]string{}
	for _, row := range stored.Rows {
		id, _ := row["_id"].(map[string]interface{})
		counts[fmt.Sprintf("%v/%v", id["store"], id["event"])] = fmt.Sprint(row["n"])
	}
	want := map[string]string{"nz/view": "2", "nz/click": "1", "au/view": "1"}
	if len(counts) != len(want) {
		t.Fatalf("summary = %v, want %v", counts, want)
	}
	for k, v := range want {
		if counts[k] != v {
			t.Errorf("%s = %s, want %s (all: %v)", k, counts[k], v, counts)
		}
	}
}

func TestAPipelineWithoutMergeAnswersWithItsRows(t *testing.T) {
	c := liveMongo(t)
	events := collection(t)
	ctx := context.Background()

	if _, err := c.Write(ctx, &connector.Data{Target: events, Operation: "INSERT_MANY",
		Params: map[string]interface{}{"documents": []interface{}{
			map[string]interface{}{"page": "home", "n": 3},
			map[string]interface{}{"page": "cart", "n": 9},
			map[string]interface{}{"page": "home", "n": 4},
		}}}); err != nil {
		t.Fatalf("INSERT_MANY: %v", err)
	}

	result, err := c.Read(ctx, connector.Query{Target: events, Pipeline: []map[string]interface{}{
		{"$group": map[string]interface{}{"_id": "$page", "total": map[string]interface{}{"$sum": "$n"}}},
		{"$sort": []interface{}{map[string]interface{}{"total": int64(-1)}}},
	}})
	if err != nil {
		t.Fatalf("pipeline: %v", err)
	}
	if len(result.Rows) != 2 {
		t.Fatalf("%d rows, want one per page", len(result.Rows))
	}
	if result.Rows[0]["_id"] != "cart" || fmt.Sprint(result.Rows[0]["total"]) != "9" {
		t.Errorf("first row = %v, want cart with 9 (sorted by total, descending)", result.Rows[0])
	}
}

func TestAPipelineTheServerRefusesSaysSo(t *testing.T) {
	c := liveMongo(t)
	_, err := c.Read(context.Background(), connector.Query{Target: collection(t), Pipeline: []map[string]interface{}{
		{"$nosuchstage": map[string]interface{}{}},
	}})
	if err == nil {
		t.Fatal("an unknown stage came back as success")
	}
}
