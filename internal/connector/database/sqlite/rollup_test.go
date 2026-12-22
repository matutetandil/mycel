package sqlite

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/matutetandil/mycel/v3/internal/connector"
)

// A rollup through a step's query (#191): INSERT ... SELECT ... ON CONFLICT
// with its window bound as times, the way cel_params hands them over.
func TestARollupWithATimeWindowSummarisesTheDay(t *testing.T) {
	c := New("db", filepath.Join(t.TempDir(), "app.db"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	if err := c.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(ctx) })

	for _, stmt := range []string{
		`CREATE TABLE events (store TEXT, event TEXT, received_at TEXT)`,
		`CREATE TABLE daily_stats (store TEXT, event TEXT, n INTEGER, PRIMARY KEY (store, event))`,
	} {
		if err := c.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}

	// Stored the way a flow stores now(): ISO-8601 text with a "T".
	day := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	insert := func(at time.Time, store, event string) {
		if err := c.Exec(ctx, `INSERT INTO events VALUES (?, ?, ?)`, store, event, at.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
	}
	insert(day.Add(time.Hour), "nz", "view")
	insert(day.Add(2*time.Hour), "nz", "view")
	insert(day.Add(2*time.Hour+15*time.Minute), "nz", "click")
	insert(day.Add(3*time.Hour), "nz", "click") // after the window
	insert(day.Add(-time.Minute), "nz", "view") // the day before
	insert(day.Add(24*time.Hour), "nz", "view") // the day after, at midnight

	rollup := connector.Query{
		RawSQL: `INSERT INTO daily_stats (store, event, n)
			SELECT store, event, COUNT(*) FROM events
			WHERE received_at >= :since AND received_at < :until
			GROUP BY store, event
			ON CONFLICT (store, event) DO UPDATE SET n = excluded.n`,
		// A window inside one day. Text compares character by character, so
		// a bound written "2026-12-21 00:30:00" against rows written
		// "2026-12-21T…" decides on the space against the T — the date
		// alone, a whole-day window, would hide it.
		Filters: map[string]interface{}{"since": day.Add(30 * time.Minute), "until": day.Add(150 * time.Minute)},
	}
	for i := 0; i < 3; i++ {
		if _, err := c.Read(ctx, rollup); err != nil {
			t.Fatalf("rollup run %d: %v", i+1, err)
		}
	}

	stored, err := c.Read(ctx, connector.Query{RawSQL: `SELECT store, event, n FROM daily_stats ORDER BY event`})
	if err != nil {
		t.Fatal(err)
	}
	got := fmt.Sprint(stored.Rows)
	want := "[map[event:click n:1 store:nz] map[event:view n:2 store:nz]]"
	if got != want {
		t.Errorf("daily_stats = %s, want %s — a time bound as other text than the column's compares wrong", got, want)
	}
}

func TestATimeIsWrittenAsISOText(t *testing.T) {
	at := time.Date(2026, 12, 21, 13, 4, 5, 0, time.FixedZone("NZDT", 13*3600))
	args := textTimes([]interface{}{at, "x", &at, time.Date(2026, 1, 2, 3, 4, 5, 500, time.UTC)})
	if args[0] != "2026-12-21T00:04:05Z" || args[2] != "2026-12-21T00:04:05Z" {
		t.Errorf("times = %#v, want UTC ISO-8601 with a T", args)
	}
	if args[1] != "x" {
		t.Errorf("a string was changed: %#v", args[1])
	}
	if args[3] != "2026-01-02T03:04:05.0000005Z" {
		t.Errorf("sub-second time = %#v", args[3])
	}
}
