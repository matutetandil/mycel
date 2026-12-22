package examples

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// The aggregation pipelines of the mongodb example (#190), run as published
// against a real MongoDB: events recorded over REST, a pipeline read that
// answers with rows, and the scheduled rollup — with its schedule shortened
// and its window moved to today, the two knobs the example exposes — merging
// the day into daily_stats.
func TestTheMongoRollupExampleSummarisesTheDay(t *testing.T) {
	if testing.Short() {
		t.Skip("starting services")
	}
	if !reachable(t, "MYCEL_TEST_MONGO_URI") {
		t.Skip("MYCEL_TEST_MONGO_URI is not set or nothing answers there")
	}

	environment := append(mongoEnv(t), "ROLLUP_SCHEDULE=@every 1s", "ROLLUP_DAYS_BACK=0")
	svc := start(t, "mongodb", environment...)
	port := svc.ports[3000]

	// A store of its own, so what earlier runs left in the shared database
	// does not count.
	store := fmt.Sprintf("test-%d", time.Now().UnixNano())
	post := func(page, event string) {
		status, answer := svc.run(t, fmt.Sprintf(
			`curl -X POST http://localhost:%d/events -H "Content-Type: application/json" -d '{"store":"%s","page":"%s","event":"%s"}'`,
			port, store, page, event))
		if status >= 300 {
			t.Fatalf("recording an event answered %d: %s", status, answer)
		}
	}
	post("home", "view")
	post("home", "view")
	post("cart", "click")

	// The pipeline read: events per page for the store, most first.
	status, answer := svc.run(t, fmt.Sprintf("curl http://localhost:%d/stats/%s", port, store))
	if status != 200 {
		t.Log(svc.tail())
		t.Fatalf("GET /stats answered %d: %s", status, answer)
	}
	var rows []map[string]interface{}
	if err := json.Unmarshal([]byte(answer), &rows); err != nil || len(rows) != 2 {
		t.Fatalf("GET /stats = %s, want a row per page and event (the dates have to match as dates)", answer)
	}
	if fmt.Sprint(rows[0]["n"]) != "2" {
		t.Errorf("first row = %v, want home/view with 2 (sorted by n)", rows[0])
	}

	// The rollup runs every second; wait for its merge.
	deadline := time.Now().Add(20 * time.Second)
	var summary []map[string]interface{}
	for time.Now().Before(deadline) {
		_, answer = svc.run(t, fmt.Sprintf("curl http://localhost:%d/stats/%s/daily", port, store))
		summary = nil
		_ = json.Unmarshal([]byte(answer), &summary)
		if len(summary) == 2 {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if len(summary) != 2 {
		t.Log(svc.tail())
		t.Fatalf("daily_stats for the store = %s, want two rows once the rollup ran", answer)
	}
	counts := map[string]string{}
	for _, row := range summary {
		id, _ := row["_id"].(map[string]interface{})
		counts[fmt.Sprintf("%v/%v", id["page"], id["event"])] = fmt.Sprint(row["n"])
		if day, _ := id["day"].(string); day != time.Now().UTC().Format("2006-01-02") {
			t.Errorf("_id.day = %v, want today", id["day"])
		}
	}
	if counts["home/view"] != "2" || counts["cart/click"] != "1" {
		t.Errorf("summary = %v, want home/view 2 and cart/click 1", counts)
	}

	// Several ticks have run by now: replaced, not added to.
	time.Sleep(2 * time.Second)
	_, answer = svc.run(t, fmt.Sprintf("curl http://localhost:%d/stats/%s/daily", port, store))
	summary = nil
	if err := json.Unmarshal([]byte(answer), &summary); err != nil || len(summary) != 2 {
		t.Errorf("after more ticks daily_stats = %s, want the same two rows", answer)
	}
	if strings.Contains(svc.tail(), "panic:") {
		t.Fatalf("the service panicked:\n%s", svc.tail())
	}
}
