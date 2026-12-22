package mongodb

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/matutetandil/mycel/v3/internal/connector"
)

// runPipeline runs an aggregation pipeline against a collection (#190).
//
// The rows the last stage produces are the result. A pipeline that ends in
// $merge or $out writes them into another collection on the server and
// answers with nothing, which is the point of using one: a day of raw events
// is summarised without a single document travelling through the service.
func (c *Connector) runPipeline(ctx context.Context, target string, stages []map[string]interface{}) (*connector.Result, error) {
	pipeline, err := toBSONPipeline(stages)
	if err != nil {
		return nil, err
	}

	// A $group over a day of events can outgrow the 100 MB a stage gets in
	// memory; spilling to disk is slower and does not fail.
	opts := options.Aggregate().SetAllowDiskUse(true)
	cursor, err := c.db.Collection(target).Aggregate(ctx, pipeline, opts)
	if err != nil {
		return nil, fmt.Errorf("aggregate on %s failed: %w", target, err)
	}
	defer cursor.Close(ctx)

	results := []map[string]interface{}{}
	for cursor.Next(ctx) {
		var doc bson.M
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode document: %w", err)
		}
		results = append(results, c.convertBSONToMap(doc))
	}
	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("cursor error: %w", err)
	}

	return &connector.Result{
		Rows:     results,
		Affected: int64(len(results)),
	}, nil
}

// toBSONPipeline turns stages as the configuration writes them into what the
// driver sends.
//
// A stage is a document with one key, and the order of the stages is the
// order of the list. Inside a stage the order of the keys does not matter to
// the server, with one exception: a $sort on several fields sorts by them in
// the order written, and a map has no order. So a $sort can be written as a
// list of single-key maps, which becomes an ordered document.
func toBSONPipeline(stages []map[string]interface{}) (mongo.Pipeline, error) {
	pipeline := make(mongo.Pipeline, 0, len(stages))
	for i, stage := range stages {
		if len(stage) != 1 {
			return nil, fmt.Errorf("pipeline stage %d has %d keys; a stage is a document with one operator", i+1, len(stage))
		}
		for name, value := range stage {
			if !strings.HasPrefix(name, "$") {
				return nil, fmt.Errorf("pipeline stage %d is %q; a stage operator starts with $", i+1, name)
			}
			converted := toBSONValue(value)
			if name == "$sort" {
				ordered, err := orderedSort(value)
				if err != nil {
					return nil, fmt.Errorf("pipeline stage %d: %w", i+1, err)
				}
				converted = ordered
			}
			pipeline = append(pipeline, bson.D{{Key: name, Value: converted}})
		}
	}
	return pipeline, nil
}

// orderedSort reads a $sort written as a list of single-key maps — the form
// that keeps the order — or as a map of one field.
func orderedSort(value interface{}) (bson.D, error) {
	switch typed := value.(type) {
	case []interface{}:
		fields := make(bson.D, 0, len(typed))
		for _, item := range typed {
			field, ok := item.(map[string]interface{})
			if !ok || len(field) != 1 {
				return nil, fmt.Errorf("$sort written as a list takes one { field = 1 | -1 } per element")
			}
			for key, dir := range field {
				fields = append(fields, bson.E{Key: key, Value: toBSONValue(dir)})
			}
		}
		return fields, nil
	case map[string]interface{}:
		if len(typed) > 1 {
			return nil, fmt.Errorf("$sort on several fields has to be a list ([{ a = 1 }, { b = -1 }]) so the order holds")
		}
		fields := bson.D{}
		for key, dir := range typed {
			fields = append(fields, bson.E{Key: key, Value: toBSONValue(dir)})
		}
		return fields, nil
	}
	return nil, fmt.Errorf("$sort takes { field = 1 | -1 } or a list of them")
}

// toBSONValue converts nested maps and lists so the driver encodes them as
// documents and arrays. Scalars — a bound time.Time included, which becomes
// a BSON date — pass through.
//
// A document is written with its keys sorted. A Go map has no order, and
// MongoDB compares embedded documents field by field in order: a $group
// whose _id is { day, store } written as { store, day } on the next run is a
// different _id, so a $merge on _id inserted the day again instead of
// replacing it — one more copy of the summary on every run.
func toBSONValue(value interface{}) interface{} {
	switch typed := value.(type) {
	case map[string]interface{}:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		doc := make(bson.D, 0, len(keys))
		for _, key := range keys {
			doc = append(doc, bson.E{Key: key, Value: toBSONValue(typed[key])})
		}
		return doc
	case []interface{}:
		arr := bson.A{}
		for _, item := range typed {
			arr = append(arr, toBSONValue(item))
		}
		return arr
	}
	return value
}
