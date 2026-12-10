package db_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yankogovedarov/movie-tracker/internal/db"
	"github.com/yankogovedarov/movie-tracker/internal/scanner"
)

// Bug 27: the stats queries used to LEFT JOIN start_events and status_changes
// together (for the removed marked_at), so the start count was multiplied by
// the number of status changes — "Стартирана 4 пъти" for two starts. With the
// join gone the count must stay exact.
func TestMediaStats_StartCountIgnoresStatusChanges(t *testing.T) {
	d := openTestDB(t)
	require.NoError(t, db.SyncScanResults(d, []scanner.VideoFile{
		{Filename: "Movie.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	}, nil))
	ctx := context.Background()
	q := db.New(d)
	media, err := q.ListOnDiskMedia(ctx)
	require.NoError(t, err)
	require.Len(t, media, 1)
	id := media[0].ID

	for i := 0; i < 2; i++ {
		require.NoError(t, q.InsertStartEvent(ctx, id))
	}
	for _, ch := range []struct{ from, to string }{{"new", "started"}, {"started", "new"}} {
		require.NoError(t, q.InsertStatusChange(ctx, db.InsertStatusChangeParams{
			MediaID:    id,
			FromStatus: sql.NullString{String: ch.from, Valid: true},
			ToStatus:   ch.to,
		}))
	}

	all, err := db.FetchMediaStats(ctx, d)
	require.NoError(t, err)
	assert.Equal(t, int64(2), all[id].StartCount, "FetchMediaStats")

	single, err := db.FetchSingleMediaStats(ctx, d, id)
	require.NoError(t, err)
	assert.Equal(t, int64(2), single.StartCount, "FetchSingleMediaStats")
}

// Bug 36 (replaces the Bug 32 GetLastStartedMediaID): the row above the list
// pages through the distinct media of the newest start events, newest first.
// started_at only has whole seconds, so quick starts tie on it; the start event
// id still orders them. A start of a media that is not in the media table
// (SQLite does not enforce the foreign key) is skipped.
func TestListRecentlyStartedMediaIDs(t *testing.T) {
	d := openTestDB(t)
	require.NoError(t, db.SyncScanResults(d, []scanner.VideoFile{
		{Filename: "First.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "Second.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
		{Filename: "Third.mkv", FolderRelativePath: "Films", SizeBytes: 3_000_000_000},
	}, nil))
	ctx := context.Background()
	q := db.New(d)

	got, err := q.ListRecentlyStartedMediaIDs(ctx, 50)
	require.NoError(t, err)
	assert.Empty(t, got, "nothing started yet")

	ids := map[string]int64{}
	media, err := q.ListOnDiskMedia(ctx)
	require.NoError(t, err)
	for _, m := range media {
		ids[m.Filename] = m.ID
	}
	require.Len(t, ids, 3)

	// Every start falls in the same second, so only the start event id can order
	// them: Second, First, Third, then Second again — its newest start counts, so
	// it comes first and only once. Neither the media id (Third, Second, First)
	// nor the first start (Third, First, Second) gives that order.
	const sameSecond = "2026-11-03 20:15:00"
	for _, name := range []string{"Second.mkv", "First.mkv", "Third.mkv", "Second.mkv"} {
		_, err = d.Exec("INSERT INTO start_events (media_id, started_at) VALUES (?, ?)", ids[name], sameSecond)
		require.NoError(t, err)
	}
	// The newest start of all belongs to a media that does not exist.
	_, err = d.Exec("INSERT INTO start_events (media_id, started_at) VALUES (999999, ?)", sameSecond)
	require.NoError(t, err)

	got, err = q.ListRecentlyStartedMediaIDs(ctx, 50)
	require.NoError(t, err)
	assert.Equal(t, []int64{ids["Second.mkv"], ids["Third.mkv"], ids["First.mkv"]}, got,
		"distinct media, newest start first by start event id, the missing media skipped")

	got, err = q.ListRecentlyStartedMediaIDs(ctx, 2)
	require.NoError(t, err)
	assert.Equal(t, []int64{ids["Second.mkv"], ids["Third.mkv"]}, got, "the limit keeps the newest ones")
}
