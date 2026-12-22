package mysql

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/matutetandil/mycel/v3/internal/connector"
)

// A rollup through a step's query (#191), against a real MySQL: the window
// is bound as times, the way cel_params hands them over, and the summary is
// written by the database — INSERT ... SELECT ... ON DUPLICATE KEY UPDATE —
// through the read path a step's query takes.
func TestAMySQLRollupMergesTheDayIntoItsSummary(t *testing.T) {
	c := liveMySQLConnector(t)
	ctx := context.Background()

	suffix := strconv.FormatInt(time.Now().UnixNano()%1e9, 36)
	events, summary := "mycel_events_"+suffix, "mycel_daily_"+suffix
	exec(t, c, `CREATE TABLE `+events+` (store VARCHAR(32), event VARCHAR(32), received_at DATETIME)`)
	exec(t, c, `CREATE TABLE `+summary+` (store VARCHAR(32), event VARCHAR(32), n INT, PRIMARY KEY (store, event))`)
	t.Cleanup(func() { exec(t, c, `DROP TABLE IF EXISTS `+events+`, `+summary) })

	day := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	for _, row := range []struct {
		at           time.Duration
		store, event string
	}{
		{time.Hour, "nz", "view"}, {2 * time.Hour, "nz", "view"}, {3 * time.Hour, "nz", "click"},
		{-time.Minute, "nz", "view"}, {24 * time.Hour, "nz", "view"},
	} {
		if _, err := c.DB().ExecContext(ctx, `INSERT INTO `+events+` VALUES (?, ?, ?)`,
			row.store, row.event, day.Add(row.at)); err != nil {
			t.Fatal(err)
		}
	}

	rollup := connector.Query{
		RawSQL: `INSERT INTO ` + summary + ` (store, event, n)
			SELECT store, event, COUNT(*) FROM ` + events + `
			WHERE received_at >= :since AND received_at < :until
			GROUP BY store, event
			ON DUPLICATE KEY UPDATE n = VALUES(n)`,
		Filters: map[string]interface{}{"since": day, "until": day.Add(24 * time.Hour)},
	}
	for i := 0; i < 3; i++ {
		if _, err := c.Read(ctx, rollup); err != nil {
			t.Fatalf("rollup run %d: %v", i+1, err)
		}
	}

	stored, err := c.Read(ctx, connector.Query{RawSQL: `SELECT store, event, n FROM ` + summary + ` ORDER BY event`})
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Rows) != 2 {
		t.Fatalf("summary = %v, want two rows", stored.Rows)
	}
	got := fmt.Sprintf("%v/%v %v/%v", stored.Rows[0]["event"], stored.Rows[0]["n"], stored.Rows[1]["event"], stored.Rows[1]["n"])
	if got != "click/1 view/2" {
		t.Errorf("summary = %s, want click/1 view/2", got)
	}
}
