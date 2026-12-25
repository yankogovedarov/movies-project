package web_test

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yankogovedarov/movie-tracker/internal/db"
	"github.com/yankogovedarov/movie-tracker/internal/scanner"
	"github.com/yankogovedarov/movie-tracker/internal/web"
)

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	tmpDir := t.TempDir()
	d, err := db.Open(filepath.Join(tmpDir, "test.db"))
	require.NoError(t, err)
	require.NoError(t, db.Migrate(d))
	t.Cleanup(func() { d.Close() })
	return d
}

func newRouter(t *testing.T, d *sql.DB) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := &web.Handlers{DB: d, DiskRoot: t.TempDir(), VLCPath: ""}
	r := gin.New()
	r.GET("/", h.Index)
	r.GET("/tree", h.Tree)
	r.GET("/media/:id/open-folder", h.OpenFolder)
	r.POST("/media/:id/start", h.StartMedia)
	r.POST("/media/:id/status", h.ChangeStatus)
	r.POST("/media/random-new/start", h.RandomNew)
	r.POST("/media/:id/for-dnd", h.SetForDnd)
	r.POST("/media/:id/for-deletion", h.SetForDeletion)
	r.POST("/media/:id/wrong-subs", h.SetWrongSubs)
	r.GET("/last-started", h.LastStartedPage)
	r.GET("/media/:id/subs", h.SubsMenu)
	r.POST("/scan", h.Scan)
	return r
}

func seedMedia(t *testing.T, d *sql.DB, files []scanner.VideoFile) {
	t.Helper()
	require.NoError(t, db.SyncScanResults(d, files, nil))
}

func TestIndexHandler_ReturnsHTML(t *testing.T) {
	d := openTestDB(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Type"), "text/html")
}

func TestIndexHandler_ShowsMediaFilenames(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Godzilla.mkv", FolderRelativePath: "Action", SizeBytes: 1_200_000_000},
		{Filename: "Dune.Part.Two.mkv", FolderRelativePath: "SciFi", SizeBytes: 2_400_000_000},
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "Godzilla.mkv")
	assert.Contains(t, body, "Dune.Part.Two.mkv")
}

func TestIndexHandler_EmptyDB_ShowsNoMediaMessage(t *testing.T) {
	d := openTestDB(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "Няма намерени медии")
}

func TestIndex_ShowsStartButton(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Movie.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Contains(t, w.Body.String(), "/start")
}

func TestOpenFolder_Returns303(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Movie.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})
	q := db.New(d)
	media, err := q.ListOnDiskMedia(context.Background())
	require.NoError(t, err)
	id := media[0].ID

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/media/%d/open-folder", id), nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusSeeOther, w.Code)
	assert.Equal(t, "/", w.Header().Get("Location"))
}

func TestStartMedia_RecordsEventAndSetsStarted(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Movie.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})
	q := db.New(d)
	media, err := q.ListOnDiskMedia(context.Background())
	require.NoError(t, err)
	require.Len(t, media, 1)
	id := media[0].ID

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/media/%d/start", id), nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusSeeOther, w.Code)

	updated, err := q.GetMediaByID(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, "started", updated.CurrentStatus)

	var eventCount int
	require.NoError(t, d.QueryRow("SELECT COUNT(*) FROM start_events WHERE media_id = ?", id).Scan(&eventCount))
	assert.Equal(t, 1, eventCount)
}

func TestStartMedia_RecordsEvent_WhenAlreadyStarted(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Movie.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})
	q := db.New(d)
	media, err := q.ListOnDiskMedia(context.Background())
	require.NoError(t, err)
	id := media[0].ID

	require.NoError(t, q.UpdateMediaStatus(context.Background(), db.UpdateMediaStatusParams{
		CurrentStatus: "started",
		ID:            id,
	}))

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/media/%d/start", id), nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusSeeOther, w.Code)

	updated, err := q.GetMediaByID(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, "started", updated.CurrentStatus)

	var eventCount int
	require.NoError(t, d.QueryRow("SELECT COUNT(*) FROM start_events WHERE media_id = ?", id).Scan(&eventCount))
	assert.Equal(t, 1, eventCount)
	assert.Equal(t, 0, statusChangeCount(t, d, id), "only new → started writes a history row")
}

func TestStartMedia_Returns404_ForUnknownID(t *testing.T) {
	d := openTestDB(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/media/999999/start", nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestChangeStatus_UpdatesAndRecordsChange(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Movie.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})
	q := db.New(d)
	media, err := q.ListOnDiskMedia(context.Background())
	require.NoError(t, err)
	id := media[0].ID

	body := "status=started"
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/media/%d/status", id), nil)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Body = io.NopCloser(strings.NewReader(body))

	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusSeeOther, w.Code)

	updated, err := q.GetMediaByID(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, "started", updated.CurrentStatus)

	var changeCount int
	require.NoError(t, d.QueryRow("SELECT COUNT(*) FROM status_changes WHERE media_id = ?", id).Scan(&changeCount))
	assert.Equal(t, 1, changeCount)
}

func TestChangeStatus_Returns404_ForUnknownID(t *testing.T) {
	d := openTestDB(t)
	body := "status=started"
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/media/999999/status", nil)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Body = io.NopCloser(strings.NewReader(body))

	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestChangeStatus_NoOp_WhenSameStatus(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Movie.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})
	q := db.New(d)
	media, err := q.ListOnDiskMedia(context.Background())
	require.NoError(t, err)
	id := media[0].ID
	currentStatus := media[0].CurrentStatus

	body := fmt.Sprintf("status=%s", currentStatus)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/media/%d/status", id), nil)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Body = io.NopCloser(strings.NewReader(body))

	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusSeeOther, w.Code)

	var changeCount int
	require.NoError(t, d.QueryRow("SELECT COUNT(*) FROM status_changes WHERE media_id = ?", id).Scan(&changeCount))
	assert.Equal(t, 0, changeCount)
}

func TestIndex_ShowsStatusIconButtons(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Movie.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	newRouter(t, d).ServeHTTP(w, req)

	body := w.Body.String()
	assert.Contains(t, body, `value="started"`)
	assert.NotContains(t, body, `value="for_dnd"`, "Bug 30: „За DnD\" is a flag, not a status")
	assert.Contains(t, body, `class="icon-btn"`)
}

func TestIndex_HasResponsiveTableClasses(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "VeryLongMovieTitle.mkv", FolderRelativePath: "Films/Action", SizeBytes: 2_000_000_000},
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	newRouter(t, d).ServeHTTP(w, req)

	body := w.Body.String()
	assert.Contains(t, body, `class="filename"`)
	assert.Contains(t, body, `class="folder"`)
	assert.Contains(t, body, `class="size"`)
	assert.Contains(t, body, `class="status"`)
	assert.Contains(t, body, `class="actions"`)
	assert.Contains(t, body, `title="VeryLongMovieTitle.mkv"`)
	assert.Contains(t, body, `title="Films/Action"`)
}

func TestScan_ReturnsRedirect(t *testing.T) {
	d := openTestDB(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/scan", nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusSeeOther, w.Code)
	assert.Equal(t, "/", w.Header().Get("Location"))
}

func TestScan_DoesNotBlockRequest(t *testing.T) {
	d := openTestDB(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/scan", nil)

	start := time.Now()
	newRouter(t, d).ServeHTTP(w, req)
	duration := time.Since(start)

	assert.Equal(t, http.StatusSeeOther, w.Code)
	assert.Less(t, duration, 100*time.Millisecond, "scan handler should return quickly")
}

func TestIndex_ShowsScanButton(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Movie.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	newRouter(t, d).ServeHTTP(w, req)

	body := w.Body.String()
	assert.Contains(t, body, `action="/scan"`)
	assert.Contains(t, body, "Сканирай")
}

func TestHandlers_WorkWithNilLogger(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Movie.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})
	q := db.New(d)
	media, err := q.ListOnDiskMedia(context.Background())
	require.NoError(t, err)
	id := media[0].ID

	router := newRouter(t, d)

	// Index
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	assert.Equal(t, http.StatusOK, w.Code)

	// StartMedia
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/media/%d/start", id), nil))
	assert.Equal(t, http.StatusSeeOther, w.Code)

	// ChangeStatus
	body := "status=new"
	w = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/media/%d/status", id), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusSeeOther, w.Code)

	// Scan
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/scan", nil))
	assert.Equal(t, http.StatusSeeOther, w.Code)
}

func TestStartMedia_HTMX_ReturnsRow(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Movie.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})
	q := db.New(d)
	media, err := q.ListOnDiskMedia(context.Background())
	require.NoError(t, err)
	id := media[0].ID

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/media/%d/start", id), nil)
	req.Header.Set("HX-Request", "true")
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Type"), "text/html")
	assert.Contains(t, w.Body.String(), `<tr id="media-`)
	assert.Contains(t, w.Body.String(), "Movie.mkv")
}

func TestChangeStatus_HTMX_ReturnsRow(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Movie.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})
	q := db.New(d)
	media, err := q.ListOnDiskMedia(context.Background())
	require.NoError(t, err)
	id := media[0].ID

	body := "status=started"
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/media/%d/status", id), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Type"), "text/html")
	assert.Contains(t, w.Body.String(), `<tr id="media-`)
}

func TestOpenFolder_HTMX_Returns200(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Movie.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})
	q := db.New(d)
	media, err := q.ListOnDiskMedia(context.Background())
	require.NoError(t, err)
	id := media[0].ID

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/media/%d/open-folder", id), nil)
	req.Header.Set("HX-Request", "true")
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestTreeHandler_ReturnsHTML(t *testing.T) {
	d := openTestDB(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/tree", nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Type"), "text/html")
}

func TestTreeHandler_ShowsFolderNames(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "A.mkv", FolderRelativePath: "Action", SizeBytes: 1_000_000_000},
		{Filename: "B.mkv", FolderRelativePath: "Drama", SizeBytes: 1_000_000_000},
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/tree", nil)
	newRouter(t, d).ServeHTTP(w, req)

	body := w.Body.String()
	assert.Contains(t, body, "Action")
	assert.Contains(t, body, "Drama")
}

func TestIndex_FilterByStatus_ReturnsOnlyMatching(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "New.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "Started.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
	})
	q := db.New(d)
	media, err := q.ListOnDiskMedia(context.Background())
	require.NoError(t, err)
	var startedID int64
	for _, m := range media {
		if m.Filename == "Started.mkv" {
			startedID = m.ID
		}
	}
	require.NoError(t, q.UpdateMediaStatus(context.Background(), db.UpdateMediaStatusParams{
		CurrentStatus: "started",
		ID:            startedID,
	}))

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?status=new", nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "New.mkv")
	assert.NotContains(t, w.Body.String(), "Started.mkv")
}

func TestIndex_FilterDisk_All_IncludesOffDisk(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "OnDisk.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "OffDisk.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
	})
	_, err := d.Exec("UPDATE media SET on_disk = 0 WHERE filename = 'OffDisk.mkv'")
	require.NoError(t, err)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?disk=all", nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "OnDisk.mkv")
	assert.Contains(t, w.Body.String(), "OffDisk.mkv")
}

func TestIndex_DefaultFilter_ExcludesOffDisk(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "OnDisk.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "OffDisk.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
	})
	_, err := d.Exec("UPDATE media SET on_disk = 0 WHERE filename = 'OffDisk.mkv'")
	require.NoError(t, err)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "OnDisk.mkv")
	assert.NotContains(t, w.Body.String(), "OffDisk.mkv")
}

func TestIndex_SortDefault_AlphabeticalByFilename(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Zebra.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "Alpha.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	newRouter(t, d).ServeHTTP(w, req)

	body := w.Body.String()
	alphaIdx := strings.Index(body, "Alpha.mkv")
	zebraIdx := strings.Index(body, "Zebra.mkv")
	assert.Greater(t, alphaIdx, -1, "Alpha.mkv should be in body")
	assert.Less(t, alphaIdx, zebraIdx, "Alpha.mkv should appear before Zebra.mkv in default sort")
}

func TestIndex_SortByLastStarted_StartedMediaFirst(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "NotStarted.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "Started.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
	})
	q := db.New(d)
	media, err := q.ListOnDiskMedia(context.Background())
	require.NoError(t, err)
	var startedID int64
	for _, m := range media {
		if m.Filename == "Started.mkv" {
			startedID = m.ID
		}
	}
	require.NotZero(t, startedID)
	require.NoError(t, q.InsertStartEvent(context.Background(), startedID))

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?sort=last_started", nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	// Bug 32: the row above the list shows Started.mkv too, so the order is
	// read from the list alone.
	list, err := parseBody(t, w.Body.String()).Find("#media-list").Html()
	require.NoError(t, err)
	startedIdx := strings.Index(list, "Started.mkv")
	notStartedIdx := strings.Index(list, "NotStarted.mkv")
	assert.Less(t, startedIdx, notStartedIdx, "Started.mkv should appear before NotStarted.mkv when sorting by last_started")
}

func TestIndex_SortByAdded_Returns200WithAllMedia(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "MovieA.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "MovieB.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?sort=added", nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "MovieA.mkv")
	assert.Contains(t, body, "MovieB.mkv")
}

func TestIndex_SortByAdded_OrdersByFileCreatedAt(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "OlderFile.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "NewerFile.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
	})

	older := time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
	_, err := d.Exec("UPDATE media SET file_created_at = ? WHERE filename = 'OlderFile.mkv'", older)
	require.NoError(t, err)
	_, err = d.Exec("UPDATE media SET file_created_at = ? WHERE filename = 'NewerFile.mkv'", newer)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?sort=added&dir=desc", nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	body := w.Body.String()
	newerIdx := strings.Index(body, "NewerFile.mkv")
	olderIdx := strings.Index(body, "OlderFile.mkv")
	assert.Greater(t, newerIdx, -1, "NewerFile.mkv should be in body")
	assert.Less(t, newerIdx, olderIdx, "NewerFile.mkv (2024) should appear before OlderFile.mkv (2023) with dir=desc")
}

func startEventCount(t *testing.T, d *sql.DB, id int64) int {
	t.Helper()
	var n int
	require.NoError(t, d.QueryRow("SELECT COUNT(*) FROM start_events WHERE media_id = ?", id).Scan(&n))
	return n
}

func mediaIDByName(t *testing.T, d *sql.DB, name string) int64 {
	t.Helper()
	q := db.New(d)
	media, err := q.ListAllMedia(context.Background())
	require.NoError(t, err)
	for _, m := range media {
		if m.Filename == name {
			return m.ID
		}
	}
	t.Fatalf("media %q not found", name)
	return 0
}

func TestRandomNew_PicksFromFilteredStatus(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "StartedPick.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "Other1.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
		{Filename: "Other2.mkv", FolderRelativePath: "Films", SizeBytes: 3_000_000_000},
	})
	q := db.New(d)

	startedID := mediaIDByName(t, d, "StartedPick.mkv")
	other1ID := mediaIDByName(t, d, "Other1.mkv")
	other2ID := mediaIDByName(t, d, "Other2.mkv")

	require.NoError(t, q.UpdateMediaStatus(context.Background(), db.UpdateMediaStatusParams{
		CurrentStatus: "started",
		ID:            startedID,
	}))
	// other1 and other2 stay "new"

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/media/random-new/start", strings.NewReader("status=started&disk=on"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	newRouter(t, d).ServeHTTP(w, req)

	// Only the started media is a candidate, so the pick is deterministic.
	assert.GreaterOrEqual(t, startEventCount(t, d, startedID), 1, "filtered (started) media should have a start event")
	assert.Equal(t, 0, startEventCount(t, d, other1ID), "non-matching media should not be started")
	assert.Equal(t, 0, startEventCount(t, d, other2ID), "non-matching media should not be started")
	assert.Equal(t, 0, statusChangeCount(t, d, startedID), "🎲 must not record a status change for an already started media")
}

func TestRandomNew_NewBecomesStarted(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "FreshMovie.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})
	q := db.New(d)
	id := mediaIDByName(t, d, "FreshMovie.mkv")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/media/random-new/start", strings.NewReader("status=new&disk=on"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	newRouter(t, d).ServeHTTP(w, req)

	updated, err := q.GetMediaByID(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, "started", updated.CurrentStatus)
	assert.GreaterOrEqual(t, startEventCount(t, d, id), 1)
}

func TestRandomNew_HTMX_DoesNotRedirect(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "NoRedirect.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/media/random-new/start", strings.NewReader("status=all&disk=on"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	newRouter(t, d).ServeHTTP(w, req)

	assert.NotEqual(t, http.StatusSeeOther, w.Code)
	assert.Empty(t, w.Header().Get("Location"))
}

func TestRandomNew_NoCandidates_HTMX(t *testing.T) {
	d := openTestDB(t)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/media/random-new/start", strings.NewReader("status=all&disk=on"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, w.Header().Get("Location"))
	assert.Contains(t, w.Body.String(), "Няма филми")
}

func TestRandomNew_LogsIndexAndPoolSize(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "LogA.mkv", FolderRelativePath: "Alpha", SizeBytes: 1_000_000_000},
		{Filename: "LogB.mkv", FolderRelativePath: "Beta", SizeBytes: 2_000_000_000},
		{Filename: "LogC.mkv", FolderRelativePath: "Gamma", SizeBytes: 3_000_000_000},
	})

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	h := &web.Handlers{DB: d, DiskRoot: t.TempDir(), VLCPath: "", Log: logger}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/media/random-new/start", h.RandomNew)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/media/random-new/start", strings.NewReader("status=all&disk=on"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.ServeHTTP(w, req)

	logOutput := buf.String()
	assert.Contains(t, logOutput, "pool=3", "log must report the size of the random pool")

	m := regexp.MustCompile(`index=([0-9]+)`).FindStringSubmatch(logOutput)
	require.Len(t, m, 2, "log must report the chosen random index")
	idx, err := strconv.Atoi(m[1])
	require.NoError(t, err)
	assert.GreaterOrEqual(t, idx, 0, "index must be >= 0")
	assert.LessOrEqual(t, idx, 2, "index must be <= pool-1")
}

// markForDeletion raises the "за изтриване" flag directly in the DB, mirroring
// the raw-SQL setup used for on_disk in the disk-filter tests.
func markForDeletion(t *testing.T, d *sql.DB, filename string) {
	t.Helper()
	_, err := d.Exec("UPDATE media SET for_deletion = 1 WHERE filename = ?", filename)
	require.NoError(t, err)
}

func forDeletionFlag(t *testing.T, d *sql.DB, id int64) int64 {
	t.Helper()
	var v int64
	require.NoError(t, d.QueryRow("SELECT for_deletion FROM media WHERE id = ?", id).Scan(&v))
	return v
}

func TestIndex_FilterForDeletion_ShowsOnlyMarked(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Keep.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "Trash.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
	})
	markForDeletion(t, d, "Trash.mkv")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?del=yes", nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "Trash.mkv")
	assert.NotContains(t, body, "Keep.mkv")
}

func TestIndex_DefaultDelFilter_ShowsBoth(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Keep.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "Trash.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
	})
	markForDeletion(t, d, "Trash.mkv")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	newRouter(t, d).ServeHTTP(w, req)

	body := w.Body.String()
	assert.Contains(t, body, "Keep.mkv")
	assert.Contains(t, body, "Trash.mkv")
}

// The flag is independent of the watch status: a started media can also be
// marked for deletion, so the two filters combine instead of excluding.
func TestIndex_ForDeletionCombinesWithStatus(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "DoneTrash.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "DoneKeep.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
		{Filename: "NewTrash.mkv", FolderRelativePath: "Films", SizeBytes: 3_000_000_000},
	})
	q := db.New(d)
	for _, name := range []string{"DoneTrash.mkv", "DoneKeep.mkv"} {
		require.NoError(t, q.UpdateMediaStatus(context.Background(), db.UpdateMediaStatusParams{
			CurrentStatus: "started",
			ID:            mediaIDByName(t, d, name),
		}))
	}
	markForDeletion(t, d, "DoneTrash.mkv")
	markForDeletion(t, d, "NewTrash.mkv")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?status=started&del=yes", nil)
	newRouter(t, d).ServeHTTP(w, req)

	body := w.Body.String()
	assert.Contains(t, body, "DoneTrash.mkv")
	assert.NotContains(t, body, "DoneKeep.mkv")
	assert.NotContains(t, body, "NewTrash.mkv")
}

func TestSetForDeletion_TogglesFlag(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Film.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})
	id := mediaIDByName(t, d, "Film.mkv")
	r := newRouter(t, d)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/media/%d/for-deletion", id), strings.NewReader("value=1"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusSeeOther, w.Code)
	assert.Equal(t, int64(1), forDeletionFlag(t, d, id))

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, fmt.Sprintf("/media/%d/for-deletion", id), strings.NewReader("value=0"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.ServeHTTP(w, req)
	assert.Equal(t, int64(0), forDeletionFlag(t, d, id))
}

func TestSetForDeletion_HTMX_ReturnsRowOnly(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Film.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})
	id := mediaIDByName(t, d, "Film.mkv")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/media/%d/for-deletion", id), strings.NewReader("value=1"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "<tr")
	assert.NotContains(t, body, "<html", "HTMX response must be the row only")
	assert.Equal(t, int64(1), forDeletionFlag(t, d, id))
}

func TestSetForDeletion_InvalidID_Returns404(t *testing.T) {
	d := openTestDB(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/media/abc/for-deletion", strings.NewReader("value=1"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	newRouter(t, d).ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestRandomNew_RespectsForDeletionFilter(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Trash.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "Other1.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
		{Filename: "Other2.mkv", FolderRelativePath: "Films", SizeBytes: 3_000_000_000},
	})
	markForDeletion(t, d, "Trash.mkv")
	trashID := mediaIDByName(t, d, "Trash.mkv")
	r := newRouter(t, d)

	for i := 0; i < 10; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/media/random-new/start",
			strings.NewReader("status=all&disk=on&del=yes"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.ServeHTTP(w, req)
	}

	assert.Equal(t, 10, startEventCount(t, d, trashID), "only the marked media may be picked")
	assert.Equal(t, 0, startEventCount(t, d, mediaIDByName(t, d, "Other1.mkv")))
	assert.Equal(t, 0, startEventCount(t, d, mediaIDByName(t, d, "Other2.mkv")))
}

// --- Bug 23: filters and sorting are remembered in the database ---

func readPrefs(t *testing.T, d *sql.DB) (status, disk, sortF, dir, q, del string) {
	t.Helper()
	row := d.QueryRow(`SELECT status_filter, disk_filter, sort_filter, dir_filter,
		q_filter, del_filter FROM ui_prefs WHERE id = 1`)
	require.NoError(t, row.Scan(&status, &disk, &sortF, &dir, &q, &del))
	return
}

func TestIndex_SavesFiltersToDB(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Alpha.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet,
		"/?status=new&disk=all&sort=size&dir=desc&q=alp&del=yes&dnd=all&subs=yes", nil)
	newRouter(t, d).ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	status, disk, sortF, dir, q, del := readPrefs(t, d)
	assert.Equal(t, "new", status)
	assert.Equal(t, "all", disk)
	assert.Equal(t, "size", sortF)
	assert.Equal(t, "desc", dir)
	assert.Equal(t, "alp", q)
	assert.Equal(t, "yes", del)

	dnd, subs := readFlagPrefs(t, d)
	assert.Equal(t, "all", dnd)
	assert.Equal(t, "yes", subs)
}

// Each of the three flag filters (👎 del, Bug 22; 👍 dnd and ⚠ subs, Bug 30)
// is remembered on its own.
func TestIndex_RestoresSavedFilters(t *testing.T) {
	for _, tc := range []struct{ param, column string }{
		{"del", "for_deletion"},
		{"dnd", "for_dnd"},
		{"subs", "wrong_subs"},
	} {
		t.Run(tc.param, func(t *testing.T) {
			d := openTestDB(t)
			seedMedia(t, d, []scanner.VideoFile{
				{Filename: "Keep.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
				{Filename: "Flagged.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
			})
			raiseFlag(t, d, tc.column, "Flagged.mkv")

			// The user filters down to the flagged media...
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/?"+tc.param+"=yes", nil)
			newRouter(t, d).ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			// ...restarts the backend, and lands on a bare "/" again.
			w = httptest.NewRecorder()
			req = httptest.NewRequest(http.MethodGet, "/", nil)
			newRouter(t, d).ServeHTTP(w, req)

			assert.Equal(t, http.StatusOK, w.Code)
			body := w.Body.String()
			assert.Contains(t, body, "Flagged.mkv")
			assert.NotContains(t, body, "Keep.mkv", "the remembered %s=yes filter must still apply", tc.param)
		})
	}
}

func TestIndex_RestoresSavedSortAndDirection(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Small.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "Big.mkv", FolderRelativePath: "Films", SizeBytes: 5_000_000_000},
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?sort=size&dir=desc", nil)
	newRouter(t, d).ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	newRouter(t, d).ServeHTTP(w, req)

	body := w.Body.String()
	assert.Less(t, strings.Index(body, "Big.mkv"), strings.Index(body, "Small.mkv"),
		"the remembered sort=size&dir=desc must put the biggest file first")
}

func TestIndex_RestoresSavedSearchQuery(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Godzilla.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "Dune.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?q=dune", nil)
	newRouter(t, d).ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	newRouter(t, d).ServeHTTP(w, req)

	body := w.Body.String()
	assert.Contains(t, body, "Dune.mkv")
	assert.NotContains(t, body, "Godzilla.mkv", "the remembered search text must still apply")
}

func TestIndex_ExplicitParamOverridesSavedPref(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Keep.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "Trash.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
	})
	markForDeletion(t, d, "Trash.mkv")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?del=yes", nil)
	newRouter(t, d).ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	// An explicit parameter wins over the remembered one and replaces it.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/?del=all", nil)
	newRouter(t, d).ServeHTTP(w, req)

	body := w.Body.String()
	assert.Contains(t, body, "Keep.mkv")
	assert.Contains(t, body, "Trash.mkv")

	_, _, _, _, _, del := readPrefs(t, d)
	assert.Equal(t, "all", del, "the explicit value must be the new remembered one")
}

func TestIndex_FreshDB_UsesDefaultFilters(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Keep.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "Trash.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
	})
	markForDeletion(t, d, "Trash.mkv")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	newRouter(t, d).ServeHTTP(w, req)

	body := w.Body.String()
	assert.Contains(t, body, "Keep.mkv")
	assert.Contains(t, body, "Trash.mkv")

	status, disk, sortF, dir, q, del := readPrefs(t, d)
	assert.Equal(t, []string{"all", "on", "name", "asc", "", "all"},
		[]string{status, disk, sortF, dir, q, del})
	assert.Equal(t, "all", readFolderPref(t, d), "the folder filter defaults to all folders")
	dnd, subs := readFlagPrefs(t, d)
	assert.Equal(t, []string{"all", "all"}, []string{dnd, subs}, "the 👍 and ⚠ filters default to all")
}

// ---------------------------------------------------------------------------
// Bug 24: тестовете не трябва да пускат VLC или Explorer
// ---------------------------------------------------------------------------

// launchRecorder заменя реалното стартиране на външна програма и запомня какво
// е щяло да бъде пуснато.
type launchRecorder struct {
	calls [][]string
}

func (r *launchRecorder) launch(name string, args ...string) error {
	r.calls = append(r.calls, append([]string{name}, args...))
	return nil
}

func newRouterWithHandlers(t *testing.T, h *web.Handlers) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/", h.Index)
	r.GET("/media/:id/open-folder", h.OpenFolder)
	r.GET("/media/:id/subs", h.SubsMenu)
	r.POST("/media/:id/start", h.StartMedia)
	r.POST("/media/random-new/start", h.RandomNew)
	return r
}

func seedOne(t *testing.T, d *sql.DB) int64 {
	t.Helper()
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Movie.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})
	media, err := db.New(d).ListOnDiskMedia(context.Background())
	require.NoError(t, err)
	return media[0].ID
}

func TestOpenFolder_UsesLauncherInsteadOfSpawningExplorer(t *testing.T) {
	d := openTestDB(t)
	id := seedOne(t, d)
	root := t.TempDir()
	rec := &launchRecorder{}
	h := &web.Handlers{DB: d, DiskRoot: root, Launcher: rec.launch}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/media/%d/open-folder", id), nil)
	newRouterWithHandlers(t, h).ServeHTTP(w, req)

	require.Len(t, rec.calls, 1)
	assert.Equal(t, []string{"explorer.exe", filepath.Join(root, "Films")}, rec.calls[0])
}

func TestOpenFolder_NilLauncher_DoesNotLaunch(t *testing.T) {
	d := openTestDB(t)
	id := seedOne(t, d)
	h := &web.Handlers{DB: d, DiskRoot: t.TempDir()}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/media/%d/open-folder", id), nil)
	newRouterWithHandlers(t, h).ServeHTTP(w, req)

	assert.Equal(t, http.StatusSeeOther, w.Code)
}

func TestStartMedia_LaunchesVLCThroughLauncher(t *testing.T) {
	d := openTestDB(t)
	id := seedOne(t, d)
	root := t.TempDir()
	rec := &launchRecorder{}
	h := &web.Handlers{DB: d, DiskRoot: root, VLCPath: `C:\fake\vlc.exe`, Launcher: rec.launch}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/media/%d/start", id), nil)
	newRouterWithHandlers(t, h).ServeHTTP(w, req)

	require.Len(t, rec.calls, 1)
	assert.Equal(t, []string{`C:\fake\vlc.exe`, filepath.Join(root, "Films", "Movie.mkv")}, rec.calls[0])
}

func TestStartMedia_WithoutVLCPath_DoesNotLaunch(t *testing.T) {
	d := openTestDB(t)
	id := seedOne(t, d)
	rec := &launchRecorder{}
	h := &web.Handlers{DB: d, DiskRoot: t.TempDir(), VLCPath: "", Launcher: rec.launch}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/media/%d/start", id), nil)
	newRouterWithHandlers(t, h).ServeHTTP(w, req)

	assert.Empty(t, rec.calls)
}

func TestRandomNew_LaunchesVLCThroughLauncher(t *testing.T) {
	d := openTestDB(t)
	seedOne(t, d)
	root := t.TempDir()
	rec := &launchRecorder{}
	h := &web.Handlers{DB: d, DiskRoot: root, VLCPath: `C:\fake\vlc.exe`, Launcher: rec.launch}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/media/random-new/start", strings.NewReader("status=all&disk=on"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	newRouterWithHandlers(t, h).ServeHTTP(w, req)

	require.Len(t, rec.calls, 1)
	assert.Equal(t, []string{`C:\fake\vlc.exe`, filepath.Join(root, "Films", "Movie.mkv")}, rec.calls[0])
}

func TestNoLaunch_TrueWhenEnvIsOne(t *testing.T) {
	t.Setenv("MOVIETRACKER_NO_LAUNCH", "1")
	assert.True(t, web.NoLaunch())
}

func TestNoLaunch_FalseWhenEnvIsUnset(t *testing.T) {
	t.Setenv("MOVIETRACKER_NO_LAUNCH", "")
	assert.False(t, web.NoLaunch())
}

func TestNoLaunch_FalseWhenEnvIsZero(t *testing.T) {
	t.Setenv("MOVIETRACKER_NO_LAUNCH", "0")
	assert.False(t, web.NoLaunch())
}

func TestNoopLauncher_DoesNothing(t *testing.T) {
	assert.NoError(t, web.NoopLauncher("explorer.exe", `C:\Windows`))
}

// ---------------------------------------------------------------------------
// Bug 26: филтър по основна папка
// ---------------------------------------------------------------------------

// readFolderPref returns the remembered main-folder filter. It is kept apart
// from readPrefs so the Bug 23 tests keep their six-value shape.
func readFolderPref(t *testing.T, d *sql.DB) string {
	t.Helper()
	var folder string
	require.NoError(t, d.QueryRow("SELECT folder_filter FROM ui_prefs WHERE id = 1").Scan(&folder))
	return folder
}

// seedMainFolders seeds one media under each of three main folders, with the
// backslash paths a real Windows scan stores. "MoviesDnD" deliberately starts
// with "Movies" to catch prefix matching. Extra files are seeded in the same
// scan, because every seedMedia call marks the earlier media off disk.
func seedMainFolders(t *testing.T, d *sql.DB, extra ...scanner.VideoFile) {
	t.Helper()
	files := []scanner.VideoFile{
		{Filename: "Tron.mkv", FolderRelativePath: `Movies\Tron Ares (2025)`, SizeBytes: 1_000_000_000},
		{Filename: "Dragons.mkv", FolderRelativePath: `MoviesDnD\Dragons`, SizeBytes: 2_000_000_000},
		{Filename: "Episode01.mkv", FolderRelativePath: `Serials\Show\Season 1`, SizeBytes: 3_000_000_000},
	}
	seedMedia(t, d, append(files, extra...))
}

// rootFile is a media directly in the disk root — it has no main folder.
var rootFile = scanner.VideoFile{Filename: "RootFile.mkv", FolderRelativePath: "", SizeBytes: 9_000_000_000}

func TestIndex_FolderFilter_ShowsOnlyThatFolder(t *testing.T) {
	d := openTestDB(t)
	seedMainFolders(t, d)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?folder=Serials", nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "Episode01.mkv", "media at any depth below the main folder must match")
	assert.NotContains(t, body, "Tron.mkv")
	assert.NotContains(t, body, "Dragons.mkv")
}

func TestIndex_FolderFilter_DoesNotMatchFolderPrefix(t *testing.T) {
	d := openTestDB(t)
	seedMainFolders(t, d)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?folder=Movies", nil)
	newRouter(t, d).ServeHTTP(w, req)

	body := w.Body.String()
	assert.Contains(t, body, "Tron.mkv")
	assert.NotContains(t, body, "Dragons.mkv", `"Movies" must not also match "MoviesDnD"`)
	assert.NotContains(t, body, "Episode01.mkv")
}

func TestIndex_FolderFilter_DefaultShowsAll(t *testing.T) {
	d := openTestDB(t)
	seedMainFolders(t, d, rootFile)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	newRouter(t, d).ServeHTTP(w, req)

	body := w.Body.String()
	for _, name := range []string{"Tron.mkv", "Dragons.mkv", "Episode01.mkv", "RootFile.mkv"} {
		assert.Contains(t, body, name)
	}
}

func TestIndex_FolderFilter_EmptyParamMeansAll(t *testing.T) {
	d := openTestDB(t)
	seedMainFolders(t, d, rootFile)

	// A remembered folder...
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?folder=Serials", nil)
	newRouter(t, d).ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	// ...is replaced by an explicit empty "folder=", which means "all folders"
	// and not "only the files in the disk root".
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/?folder=", nil)
	newRouter(t, d).ServeHTTP(w, req)

	body := w.Body.String()
	for _, name := range []string{"Tron.mkv", "Dragons.mkv", "Episode01.mkv", "RootFile.mkv"} {
		assert.Contains(t, body, name)
	}
	assert.Equal(t, "all", readFolderPref(t, d))
}

func TestIndex_FolderFilter_AcceptsForwardSlashPaths(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Movie.mkv", FolderRelativePath: "Films/Action", SizeBytes: 1_000_000_000},
		{Filename: "Nature.mkv", FolderRelativePath: "Docs/Nature", SizeBytes: 2_000_000_000},
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?folder=Films", nil)
	newRouter(t, d).ServeHTTP(w, req)

	body := w.Body.String()
	assert.Contains(t, body, "Movie.mkv")
	assert.NotContains(t, body, "Nature.mkv")
}

func TestIndex_FolderFilter_CombinesWithStatus(t *testing.T) {
	d := openTestDB(t)
	seedMainFolders(t, d, scanner.VideoFile{
		Filename: "Episode02.mkv", FolderRelativePath: `Serials\Show\Season 1`, SizeBytes: 4_000_000_000,
	})
	q := db.New(d)
	for _, name := range []string{"Tron.mkv", "Episode01.mkv"} {
		require.NoError(t, q.UpdateMediaStatus(context.Background(), db.UpdateMediaStatusParams{
			CurrentStatus: "started",
			ID:            mediaIDByName(t, d, name),
		}))
	}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?folder=Serials&status=started", nil)
	newRouter(t, d).ServeHTTP(w, req)

	body := w.Body.String()
	assert.Contains(t, body, "Episode01.mkv")
	assert.NotContains(t, body, "Episode02.mkv", "a new media in the folder is hidden by the status filter")
	assert.NotContains(t, body, "Tron.mkv", "a started media outside the folder is hidden by the folder filter")
}

func TestIndex_SavesFolderFilterToDB(t *testing.T) {
	d := openTestDB(t)
	seedMainFolders(t, d)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?folder=Serials", nil)
	newRouter(t, d).ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	assert.Equal(t, "Serials", readFolderPref(t, d))
}

func TestIndex_RestoresSavedFolderFilter(t *testing.T) {
	d := openTestDB(t)
	seedMainFolders(t, d)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?folder=Serials", nil)
	newRouter(t, d).ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	// A restart (new router, same database) lands on a bare "/" again.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	newRouter(t, d).ServeHTTP(w, req)

	body := w.Body.String()
	assert.Contains(t, body, "Episode01.mkv")
	assert.NotContains(t, body, "Tron.mkv", "the remembered folder filter must still apply")
	assert.NotContains(t, body, "Dragons.mkv", "the remembered folder filter must still apply")
}

func TestRandomNew_RespectsFolderFilter(t *testing.T) {
	d := openTestDB(t)
	seedMainFolders(t, d)
	r := newRouter(t, d)

	for i := 0; i < 10; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/media/random-new/start",
			strings.NewReader("status=all&disk=on&del=all&folder=Serials"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.ServeHTTP(w, req)
	}

	assert.Equal(t, 10, startEventCount(t, d, mediaIDByName(t, d, "Episode01.mkv")),
		"only the media under the chosen folder may be picked")
	assert.Equal(t, 0, startEventCount(t, d, mediaIDByName(t, d, "Tron.mkv")))
	assert.Equal(t, 0, startEventCount(t, d, mediaIDByName(t, d, "Dragons.mkv")))
}

// Both non-HTMX redirects (after a pick and when nothing matches) must lead back
// to the same folder, with the name query-escaped.
func TestRandomNew_RedirectCarriesEscapedFolder(t *testing.T) {
	const folder = "99 Гледани"
	want := "folder=" + url.QueryEscape(folder)

	post := func(t *testing.T, d *sql.DB) *httptest.ResponseRecorder {
		t.Helper()
		form := url.Values{
			"status": {"all"},
			"disk":   {"on"},
			"del":    {"all"},
			"folder": {folder},
		}
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/media/random-new/start", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		newRouter(t, d).ServeHTTP(w, req)
		return w
	}

	t.Run("after a pick", func(t *testing.T) {
		d := openTestDB(t)
		seedMedia(t, d, []scanner.VideoFile{
			{Filename: "Watched.mkv", FolderRelativePath: folder + `\Old Film`, SizeBytes: 1_000_000_000},
		})

		w := post(t, d)

		require.Equal(t, http.StatusSeeOther, w.Code)
		assert.Contains(t, w.Header().Get("Location"), want)
		assert.Equal(t, 1, startEventCount(t, d, mediaIDByName(t, d, "Watched.mkv")),
			"the media under the folder must be the one picked")
	})

	t.Run("when nothing matches", func(t *testing.T) {
		d := openTestDB(t)

		w := post(t, d)

		require.Equal(t, http.StatusSeeOther, w.Code)
		assert.Contains(t, w.Header().Get("Location"), want)
	})
}

// ---------------------------------------------------------------------------
// Bug 27: без завършени статуси + „За DnD"
// ---------------------------------------------------------------------------

// setStatus sets a media's status directly, without a status_changes row.
func setStatus(t *testing.T, d *sql.DB, filename, status string) {
	t.Helper()
	require.NoError(t, db.New(d).UpdateMediaStatus(context.Background(), db.UpdateMediaStatusParams{
		CurrentStatus: status,
		ID:            mediaIDByName(t, d, filename),
	}))
}

func statusChangeCount(t *testing.T, d *sql.DB, id int64) int {
	t.Helper()
	var n int
	require.NoError(t, d.QueryRow("SELECT COUNT(*) FROM status_changes WHERE media_id = ?", id).Scan(&n))
	return n
}

// A removed status (an old form, a stale browser tab or a hand-made request)
// must not get back into the database: the completed statuses (Bug 27) and
// „За DnD", which became the 👍 flag (Bug 30). The allowlist also replaced the
// old empty-status check, so an empty value is rejected too.
func TestChangeStatus_RejectsRemovedStatus(t *testing.T) {
	for _, status := range []string{"completed_both", "completed_yanko", "completed_liza", "for_dnd", "bogus", ""} {
		name := status
		if name == "" {
			name = "empty"
		}
		t.Run(name, func(t *testing.T) {
			d := openTestDB(t)
			id := seedOne(t, d)

			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/media/%d/status", id), strings.NewReader("status="+status))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			newRouter(t, d).ServeHTTP(w, req)

			assert.Equal(t, http.StatusBadRequest, w.Code)
			updated, err := db.New(d).GetMediaByID(context.Background(), id)
			require.NoError(t, err)
			assert.Equal(t, "new", updated.CurrentStatus, "the status must not change")
			assert.Equal(t, 0, statusChangeCount(t, d, id), "no history row may be written")
		})
	}
}

// ---------------------------------------------------------------------------
// Bug 27: 🎲 изписва филма + без „Детайли"
// ---------------------------------------------------------------------------

// postRandomHTMX sends the 🎲 form the way HTMX does and returns the response.
func postRandomHTMX(t *testing.T, d *sql.DB) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/media/random-new/start", strings.NewReader("status=all&disk=on"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	newRouter(t, d).ServeHTTP(w, req)
	return w
}

// Bug 32: 🎲 shows the started film in the row above the list instead of the
// „🎲 Стартирах: …" flash. Both rows of the media come out of band and nothing
// else, so the hx-target (#flash) is emptied. Every part is a <tr>, so htmx
// parses the response in one table context.
func TestRandomNew_HTMX_BothRowsOOB_NoFlash(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "OobMovie.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})
	id := mediaIDByName(t, d, "OobMovie.mkv")

	w := postRandomHTMX(t, d)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Type"), "text/html")
	body := w.Body.String()
	assert.NotContains(t, body, "Стартирах", "the 🎲 flash is gone")

	var ids []string
	rowParts(t, body).Each(func(_ int, row *goquery.Selection) {
		rowID := row.AttrOr("id", "")
		ids = append(ids, rowID)
		assert.Equal(t, "true", row.AttrOr("hx-swap-oob", ""), "row %s must be swapped out of band", rowID)
		assert.Equal(t, "OobMovie.mkv", strings.TrimSpace(row.Find("td.filename button.filename-link").Text()), rowID)
		assert.Contains(t, row.Find(".start-info").Text(), "Стартирана 1 пъти", rowID)
		if rowID == "last-started" {
			// Bug 37: the row above the list shows no status.
			assert.Equal(t, 0, row.Find("td.status").Length(), "the row above the list has no status")
			// Bug 36: a start makes the film the newest of the history.
			assertPager(t, row, 0, 1)
		} else {
			assert.Equal(t, "Старт", strings.TrimSpace(row.Find("td.status").Text()), rowID)
		}
	})
	assert.ElementsMatch(t, []string{fmt.Sprintf("media-%d", id), "last-started"}, ids,
		"expected exactly the media's list row and the row above the list")
}

func TestRandomNew_HTMX_EscapesFilename(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Evil<b>Bold</b>.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})

	body := postRandomHTMX(t, d).Body.String()

	assert.Contains(t, body, "Evil&lt;b&gt;Bold&lt;/b&gt;.mkv", "the filename must be HTML-escaped in the rows")
	assert.NotContains(t, body, "<b>", "no markup from the filename may reach the page")
}

// The details view is removed: GET /media/:id answers 404.
func TestMediaDetail_RouteRemoved(t *testing.T) {
	d := openTestDB(t)
	id := seedOne(t, d)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/media/%d", id), nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

// ---------------------------------------------------------------------------
// Bug 30: без превод
// ---------------------------------------------------------------------------

// The translation filter is removed: an old bookmark or a hand-made request
// with trans=… must not narrow the list, and a bare "/" afterwards (as after a
// restart) must not bring the old value back either.
func TestIndex_IgnoresTransParam(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Alpha.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "Beta.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
	})

	for _, target := range []string{"/?trans=bg", "/"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		newRouter(t, d).ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		body := w.Body.String()
		assert.Contains(t, body, "Alpha.mkv", "GET %s must show every media", target)
		assert.Contains(t, body, "Beta.mkv", "GET %s must show every media", target)
	}
}

// trans=… must not narrow the 🎲 pool either, and the redirect back to the list
// (without HTMX) must not carry it on.
func TestRandomNew_IgnoresTransParam(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Pick.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
	})
	r := newRouter(t, d)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/media/random-new/start", strings.NewReader("status=all&disk=on&trans=bg"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	r.ServeHTTP(w, req)
	assert.Contains(t, w.Body.String(), "Pick.mkv", "trans=bg must not empty the pool")

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/media/random-new/start", strings.NewReader("status=all&disk=on&trans=bg"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusSeeOther, w.Code)
	assert.NotContains(t, w.Header().Get("Location"), "trans=", "the redirect must not carry the removed parameter")

	assert.Equal(t, 2, startEventCount(t, d, mediaIDByName(t, d, "Pick.mkv")), "both requests must start the media")
}

// ---------------------------------------------------------------------------
// Bug 30: the three flags 👍 👎 ⚠ (👍 and 👎 exclude each other since Bug 33, see below)
// ---------------------------------------------------------------------------

// raiseFlag raises one of the three flags (for_dnd, for_deletion, wrong_subs)
// directly in the DB, like markForDeletion.
func raiseFlag(t *testing.T, d *sql.DB, column, filename string) {
	t.Helper()
	_, err := d.Exec("UPDATE media SET "+column+" = 1 WHERE filename = ?", filename)
	require.NoError(t, err)
}

// flagValue returns one of the three flags of a media straight from the DB.
func flagValue(t *testing.T, d *sql.DB, column string, id int64) int64 {
	t.Helper()
	var v int64
	require.NoError(t, d.QueryRow("SELECT "+column+" FROM media WHERE id = ?", id).Scan(&v))
	return v
}

// readFlagPrefs returns the remembered 👍 and ⚠ filters. Like readFolderPref it
// is kept apart from readPrefs, so the Bug 23 tests keep their six-value shape.
func readFlagPrefs(t *testing.T, d *sql.DB) (dnd, subs string) {
	t.Helper()
	require.NoError(t, d.QueryRow("SELECT dnd_filter, subs_filter FROM ui_prefs WHERE id = 1").Scan(&dnd, &subs))
	return
}

// dnd=yes and subs=yes narrow the list to the media with the 👍 / ⚠ flag
// raised, like del=yes does for 👎; "all" shows every media again.
func TestIndex_FlagFilters(t *testing.T) {
	for _, tc := range []struct{ param, column string }{
		{"dnd", "for_dnd"},
		{"subs", "wrong_subs"},
	} {
		t.Run(tc.param, func(t *testing.T) {
			d := openTestDB(t)
			seedMedia(t, d, []scanner.VideoFile{
				{Filename: "Flagged.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
				{Filename: "Plain.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
			})
			raiseFlag(t, d, tc.column, "Flagged.mkv")

			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/?"+tc.param+"=yes", nil)
			newRouter(t, d).ServeHTTP(w, req)

			require.Equal(t, http.StatusOK, w.Code)
			body := w.Body.String()
			assert.Contains(t, body, "Flagged.mkv")
			assert.NotContains(t, body, "Plain.mkv", "%s=yes must hide the media without the flag", tc.param)

			w = httptest.NewRecorder()
			req = httptest.NewRequest(http.MethodGet, "/?"+tc.param+"=all", nil)
			newRouter(t, d).ServeHTTP(w, req)

			body = w.Body.String()
			assert.Contains(t, body, "Flagged.mkv")
			assert.Contains(t, body, "Plain.mkv", "%s=all must show every media", tc.param)
		})
	}
}

// ⚠ is independent of 👍 and 👎 (Bug 33: those two exclude each other, see
// TestIndex_LikeAndDislikeFiltersExclude): its filter combines with either of
// them and with the status.
func TestIndex_WrongSubsFilter_CombinesWithOthers(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "LikeSubs.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "DislikeSubs.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
		{Filename: "OnlyLike.mkv", FolderRelativePath: "Films", SizeBytes: 3_000_000_000},
		{Filename: "OnlyDislike.mkv", FolderRelativePath: "Films", SizeBytes: 4_000_000_000},
		{Filename: "OnlySubs.mkv", FolderRelativePath: "Films", SizeBytes: 5_000_000_000},
	})
	raiseFlag(t, d, "for_dnd", "LikeSubs.mkv")
	raiseFlag(t, d, "wrong_subs", "LikeSubs.mkv")
	raiseFlag(t, d, "for_deletion", "DislikeSubs.mkv")
	raiseFlag(t, d, "wrong_subs", "DislikeSubs.mkv")
	raiseFlag(t, d, "for_dnd", "OnlyLike.mkv")
	raiseFlag(t, d, "for_deletion", "OnlyDislike.mkv")
	raiseFlag(t, d, "wrong_subs", "OnlySubs.mkv")
	setStatus(t, d, "OnlyLike.mkv", "started")
	setStatus(t, d, "OnlySubs.mkv", "started")

	// Every request names status, dnd, del and subs: a missing one would fall back
	// to the value the previous request remembered.
	for _, tc := range []struct {
		target string
		want   []string
	}{
		{"/?status=all&dnd=yes&del=all&subs=all", []string{"LikeSubs.mkv", "OnlyLike.mkv"}},
		{"/?status=all&dnd=all&del=yes&subs=all", []string{"DislikeSubs.mkv", "OnlyDislike.mkv"}},
		{"/?status=all&dnd=all&del=all&subs=yes", []string{"LikeSubs.mkv", "DislikeSubs.mkv", "OnlySubs.mkv"}},
		{"/?status=all&dnd=yes&del=all&subs=yes", []string{"LikeSubs.mkv"}},
		{"/?status=all&dnd=all&del=yes&subs=yes", []string{"DislikeSubs.mkv"}},
		{"/?status=started&dnd=yes&del=all&subs=all", []string{"OnlyLike.mkv"}},
		{"/?status=started&dnd=all&del=all&subs=yes", []string{"OnlySubs.mkv"}},
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, tc.target, nil)
		newRouter(t, d).ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		body := w.Body.String()
		for _, name := range []string{"LikeSubs.mkv", "DislikeSubs.mkv", "OnlyLike.mkv", "OnlyDislike.mkv", "OnlySubs.mkv"} {
			if slices.Contains(tc.want, name) {
				assert.Contains(t, body, name, "GET %s", tc.target)
			} else {
				assert.NotContains(t, body, name, "GET %s", tc.target)
			}
		}
	}
}

// The three flags share one handler: value=1 raises the flag, value=0 clears
// it; with HTMX the updated row comes back first (the row above the list
// follows out of band, Bug 32, only while it shows this media, Bug 36), with
// the button highlighted; a bad id is a 404.
func TestSetFlag_TogglesAndReturnsRow(t *testing.T) {
	for _, tc := range []struct{ route, column, title string }{
		{"for-dnd", "for_dnd", "За DnD"},
		{"for-deletion", "for_deletion", "За изтриване"},
		{"wrong-subs", "wrong_subs", "Грешни субтитри"},
	} {
		t.Run(tc.route, func(t *testing.T) {
			d := openTestDB(t)
			id := seedOne(t, d)
			r := newRouter(t, d)
			post := func(target, value string, htmx bool) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, target, strings.NewReader("value="+value))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				if htmx {
					req.Header.Set("HX-Request", "true")
				}
				r.ServeHTTP(w, req)
				return w
			}
			target := fmt.Sprintf("/media/%d/%s", id, tc.route)

			w := post(target, "1", false)
			assert.Equal(t, http.StatusSeeOther, w.Code)
			assert.Equal(t, int64(1), flagValue(t, d, tc.column, id), "value=1 must raise the flag")

			w = post(target, "0", false)
			assert.Equal(t, http.StatusSeeOther, w.Code)
			assert.Equal(t, int64(0), flagValue(t, d, tc.column, id), "value=0 must clear the flag")

			w = post(target, "1", true)
			assert.Equal(t, http.StatusOK, w.Code)
			body := w.Body.String()
			assert.True(t, strings.HasPrefix(strings.TrimSpace(body), fmt.Sprintf(`<tr id="media-%d"`, id)),
				"the HTMX response must be the media's row, got %.80q", body)
			assert.NotContains(t, body, "<html", "HTMX response must be the row only")
			// Bug 36: the row above the list comes back with the conditional
			// selector. With nothing ever started that row is the empty hidden
			// placeholder, which has no data-media-id, so htmx swaps nothing.
			last := rowParts(t, body).Filter("#last-started")
			require.Equal(t, 1, last.Length(), "expected the row above the list out of band")
			assert.Equal(t, fmt.Sprintf("outerHTML:#last-started[data-media-id='%d']", id), last.AttrOr("hx-swap-oob", ""),
				"a flag swaps the row above the list only while it shows this media")
			assert.Equal(t, int64(1), flagValue(t, d, tc.column, id))
			// The HTML parser drops a bare <tr> outside a table, hence the wrapper.
			class := parseBody(t, "<table>"+body+"</table>").
				Find(fmt.Sprintf("td.actions button[title='%s']", tc.title)).AttrOr("class", "")
			assert.Contains(t, class, "filter-active", "the returned row must show the raised flag")

			w = post("/media/abc/"+tc.route, "1", false)
			assert.Equal(t, http.StatusNotFound, w.Code, "a bad id must be a 404")
		})
	}
}

// Starting a media only moves new → started; the flags stay as they are.
func TestStartMedia_KeepsFlags(t *testing.T) {
	d := openTestDB(t)
	id := seedOne(t, d)
	raiseFlag(t, d, "for_dnd", "Movie.mkv")
	raiseFlag(t, d, "wrong_subs", "Movie.mkv")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/media/%d/start", id), nil)
	newRouter(t, d).ServeHTTP(w, req)

	assert.Equal(t, http.StatusSeeOther, w.Code)
	updated, err := db.New(d).GetMediaByID(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, "started", updated.CurrentStatus)
	assert.Equal(t, 1, startEventCount(t, d, id), "a start event must be recorded")
	assert.Equal(t, int64(1), flagValue(t, d, "for_dnd", id), "👍 must stay raised")
	assert.Equal(t, int64(0), flagValue(t, d, "for_deletion", id), "👎 must stay lowered")
	assert.Equal(t, int64(1), flagValue(t, d, "wrong_subs", id), "⚠ must stay raised")
}

// 🎲 follows the same rule as "Стартирай": new → started, the flags untouched.
func TestRandomNew_KeepsFlags(t *testing.T) {
	d := openTestDB(t)
	id := seedOne(t, d)
	raiseFlag(t, d, "for_dnd", "Movie.mkv")
	raiseFlag(t, d, "wrong_subs", "Movie.mkv")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/media/random-new/start", strings.NewReader("status=all&disk=on"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	newRouter(t, d).ServeHTTP(w, req)

	updated, err := db.New(d).GetMediaByID(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, "started", updated.CurrentStatus)
	assert.Equal(t, 1, startEventCount(t, d, id), "a start event must be recorded")
	assert.Equal(t, int64(1), flagValue(t, d, "for_dnd", id), "👍 must stay raised")
	assert.Equal(t, int64(0), flagValue(t, d, "for_deletion", id), "👎 must stay lowered")
	assert.Equal(t, int64(1), flagValue(t, d, "wrong_subs", id), "⚠ must stay raised")
}

// 🎲 picks from the list the 👍 / ⚠ filters show, and without HTMX it leads
// back to that same list.
func TestRandomNew_RespectsFlagFilters(t *testing.T) {
	for _, tc := range []struct{ param, column string }{
		{"dnd", "for_dnd"},
		{"subs", "wrong_subs"},
	} {
		t.Run(tc.param, func(t *testing.T) {
			d := openTestDB(t)
			seedMedia(t, d, []scanner.VideoFile{
				{Filename: "Flagged.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
				{Filename: "Other1.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
				{Filename: "Other2.mkv", FolderRelativePath: "Films", SizeBytes: 3_000_000_000},
			})
			raiseFlag(t, d, tc.column, "Flagged.mkv")
			r := newRouter(t, d)

			var w *httptest.ResponseRecorder
			for i := 0; i < 10; i++ {
				w = httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, "/media/random-new/start",
					strings.NewReader("status=all&disk=on&"+tc.param+"=yes"))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				r.ServeHTTP(w, req)
			}

			assert.Equal(t, 10, startEventCount(t, d, mediaIDByName(t, d, "Flagged.mkv")),
				"only the flagged media may be picked")
			assert.Equal(t, 0, startEventCount(t, d, mediaIDByName(t, d, "Other1.mkv")))
			assert.Equal(t, 0, startEventCount(t, d, mediaIDByName(t, d, "Other2.mkv")))

			require.Equal(t, http.StatusSeeOther, w.Code)
			assert.Contains(t, w.Header().Get("Location"), tc.param+"=yes",
				"the redirect must lead back to the same flag filter")
		})
	}
}

// ---------------------------------------------------------------------------
// Bug 32: последно стартираният филм над таблицата
// ---------------------------------------------------------------------------

// startViaRoute starts a media the way the list does without HTMX, so its start
// event, status and stats are real.
func startViaRoute(t *testing.T, d *sql.DB, id int64) {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/media/%d/start", id), nil)
	newRouter(t, d).ServeHTTP(w, req)
	require.Equal(t, http.StatusSeeOther, w.Code)
}

// rowParts parses an HTMX row response in a table context, as htmx does, and
// returns its parts. Every part must be a <tr>: the HTML parser moves anything
// else (an element or text) out of the table, in front of it.
func rowParts(t *testing.T, body string) *goquery.Selection {
	t.Helper()
	doc := parseBody(t, "<table><tbody>"+body+"</tbody></table>")
	require.Equal(t, 1, doc.Find("body").Contents().Length(),
		"every part of the response must be a <tr>, got %.200q", body)
	parts := doc.Find("tbody").Children()
	require.Equal(t, 0, parts.Not("tr").Length(), "every part of the response must be a <tr>, got %.200q", body)
	return parts
}

// mediaActions are the HTMX actions of a media row — the name, a status form
// and the three flags — with a check that a row shows the action's result. The
// media was started once before, so it is the last started one, "started", and
// every flag is lowered.
var mediaActions = []struct {
	check       func(t *testing.T, row *goquery.Selection)
	route, form string
}{
	{route: "start", check: func(t *testing.T, row *goquery.Selection) {
		assert.Contains(t, row.Find(".start-info").Text(), "Стартирана 2 пъти")
	}},
	{route: "status", form: "status=new", check: func(t *testing.T, row *goquery.Selection) {
		if row.AttrOr("id", "") == "last-started" {
			// Bug 37: the row above the list shows no status.
			assert.Equal(t, 0, row.Find("td.status").Length(), "the row above the list has no status")
			return
		}
		assert.Equal(t, "Нова", strings.TrimSpace(row.Find("td.status").Text()))
	}},
	{route: "for-dnd", form: "value=1", check: flagRaisedIn("За DnD")},
	{route: "for-deletion", form: "value=1", check: flagRaisedIn("За изтриване")},
	{route: "wrong-subs", form: "value=1", check: flagRaisedIn("Грешни субтитри")},
}

func flagRaisedIn(title string) func(t *testing.T, row *goquery.Selection) {
	return func(t *testing.T, row *goquery.Selection) {
		btn := row.Find(fmt.Sprintf("td.actions button.icon-btn[title='%s']", title))
		require.Equal(t, 1, btn.Length(), "expected the %s button", title)
		assert.Contains(t, btn.AttrOr("class", ""), "filter-active", "the %s flag must show raised", title)
	}
}

// postMediaAction sends a row action the way htmx does. hxTarget is the id of
// the row the form sits in ("" leaves the header out).
func postMediaAction(t *testing.T, d *sql.DB, id int64, route, form, hxTarget string) string {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/media/%d/%s", id, route), strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	if hxTarget != "" {
		req.Header.Set("HX-Target", hxTarget)
	}
	newRouter(t, d).ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	return w.Body.String()
}

// From a list row (htmx sends HX-Target: media-N; no header keeps the old
// default) the list row comes first and replaces the row the form sits in; the
// row above the list follows out of band with the fresh data. Bug 36: a start
// always moves that row to the started media, a status or a flag only while it
// shows this media — the conditional selector (compared parsed: templ escapes
// the quotes), so a row paged to another media stays where it is.
func TestMediaActions_FromTable_LastStartedIsOOB(t *testing.T) {
	for _, action := range mediaActions {
		for _, header := range []string{"", "media-N"} {
			t.Run(action.route+"/"+cmp.Or(header, "no HX-Target"), func(t *testing.T) {
				d := openTestDB(t)
				id := seedOne(t, d)
				startViaRoute(t, d, id)
				rowID := fmt.Sprintf("media-%d", id)
				hxTarget := strings.Replace(header, "media-N", rowID, 1)

				body := postMediaAction(t, d, id, action.route, action.form, hxTarget)

				assert.True(t, strings.HasPrefix(strings.TrimSpace(body), `<tr id="`+rowID+`">`),
					"the list row must come first and not out of band, got %.80q", body)
				parts := rowParts(t, body)
				require.Equal(t, 2, parts.Length(), "expected the list row and the row above the list")

				row := parts.Filter("#" + rowID)
				require.Equal(t, 1, row.Length())
				_, oob := row.Attr("hx-swap-oob")
				assert.False(t, oob, "the list row is the main swap")
				action.check(t, row)

				last := parts.Filter("#last-started")
				require.Equal(t, 1, last.Length())
				wantOOB := fmt.Sprintf("outerHTML:#last-started[data-media-id='%d']", id)
				if action.route == "start" {
					wantOOB = "true"
				}
				assert.Equal(t, wantOOB, last.AttrOr("hx-swap-oob", ""), "the row above the list is swapped out of band")
				assert.Equal(t, strconv.FormatInt(id, 10), last.AttrOr("data-media-id", ""))
				assert.Equal(t, "Movie.mkv", strings.TrimSpace(last.Find("td.filename button.filename-link").Text()))
				action.check(t, last)
				assertPager(t, last, 0, 1)
			})
		}
	}
}

// From the row above the list (htmx sends HX-Target: last-started) that row
// comes first and the media's list row follows out of band.
func TestMediaActions_FromLastStartedRow_IsPrimary(t *testing.T) {
	for _, action := range mediaActions {
		t.Run(action.route, func(t *testing.T) {
			d := openTestDB(t)
			id := seedOne(t, d)
			startViaRoute(t, d, id)
			rowID := fmt.Sprintf("media-%d", id)

			body := postMediaAction(t, d, id, action.route, action.form, "last-started")

			// Bug 36: the row names its media in data-media-id.
			assert.True(t, strings.HasPrefix(strings.TrimSpace(body), fmt.Sprintf(`<tr id="last-started" data-media-id="%d">`, id)),
				"the row above the list must come first and not out of band, got %.80q", body)
			parts := rowParts(t, body)
			require.Equal(t, 2, parts.Length(), "expected the row above the list and the list row")

			last := parts.Filter("#last-started")
			require.Equal(t, 1, last.Length())
			_, oob := last.Attr("hx-swap-oob")
			assert.False(t, oob, "the row above the list is the main swap")
			action.check(t, last)

			row := parts.Filter("#" + rowID)
			require.Equal(t, 1, row.Length())
			assert.Equal(t, "true", row.AttrOr("hx-swap-oob", ""), "the list row is swapped out of band")
			action.check(t, row)
		})
	}
}

// A start event of a media that does not exist (SQLite does not enforce the
// foreign key) is skipped by the history (Bug 36), so it can no longer leave the
// row above the list without a media: an action from that row keeps the media
// the user clicked, as the only one of the history, and the page shows it too.
func TestMediaActions_FromLastStartedRow_SkipsStartOfMissingMedia(t *testing.T) {
	d := openTestDB(t)
	id := seedOne(t, d)
	startViaRoute(t, d, id)
	_, err := d.Exec("INSERT INTO start_events (media_id) VALUES (999999)")
	require.NoError(t, err)

	body := postMediaAction(t, d, id, "for-dnd", "value=1", "last-started")

	assert.True(t, strings.HasPrefix(strings.TrimSpace(body), fmt.Sprintf(`<tr id="last-started" data-media-id="%d">`, id)),
		"the row above the list must stay the main swap and visible, got %.80q", body)
	last := rowParts(t, body).Filter("#last-started")
	require.Equal(t, 1, last.Length())
	_, hidden := last.Attr("hidden")
	assert.False(t, hidden, "the clicked row must not disappear")
	assert.Equal(t, "Movie.mkv", strings.TrimSpace(last.Find("td.filename button.filename-link").Text()))
	flagRaisedIn("За DnD")(t, last)
	assertPager(t, last, 0, 1)

	rendered := getPage(t, d, "/").Find("table.last-started tr#last-started")
	require.Equal(t, 1, rendered.Length())
	assert.Equal(t, "Movie.mkv", strings.TrimSpace(rendered.Find("td.filename button.filename-link").Text()),
		"the page skips the missing media's start as well")
	assertPager(t, rendered, 0, 1)
}

// Starting another media from the list moves the row above the list to it
// (unconditionally); a flag raised on a media that is not the one shown sends
// that media's row with the conditional selector (Bug 36), which the browser
// ignores while the row shows the last started one.
func TestMediaActions_FromTable_LastStartedFollowsNewestStart(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Old.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "New.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
	})
	oldID, newID := mediaIDByName(t, d, "Old.mkv"), mediaIDByName(t, d, "New.mkv")
	startViaRoute(t, d, oldID)

	lastRow := func(body string) *goquery.Selection {
		last := rowParts(t, body).Filter("#last-started")
		require.Equal(t, 1, last.Length(), "expected the row above the list out of band")
		return last
	}

	last := lastRow(postMediaAction(t, d, newID, "for-dnd", "value=1", fmt.Sprintf("media-%d", newID)))
	assert.Equal(t, fmt.Sprintf("outerHTML:#last-started[data-media-id='%d']", newID), last.AttrOr("hx-swap-oob", ""),
		"a flag swaps the row above the list only while it shows the flagged media, so Old.mkv stays")
	assert.Equal(t, "New.mkv", strings.TrimSpace(last.Find("td.filename button.filename-link").Text()))
	// New.mkv was never started: it is not in the history of the one start.
	assertPager(t, last, -1, 1)

	last = lastRow(postMediaAction(t, d, newID, "start", "", fmt.Sprintf("media-%d", newID)))
	assert.Equal(t, "true", last.AttrOr("hx-swap-oob", ""), "the newest start moves the row above the list")
	assert.Equal(t, "New.mkv", strings.TrimSpace(last.Find("td.filename button.filename-link").Text()))
	assertPager(t, last, 0, 2)
}

// ---------------------------------------------------------------------------
// Bug 33: 👍 and 👎 exclude each other; ⚠ stays independent
// ---------------------------------------------------------------------------

// postFlag posts one flag toggle. htmx=true swaps the row like the row's form
// does, otherwise the browser is redirected back to the list.
func postFlag(t *testing.T, d *sql.DB, id int64, route, value string, htmx bool) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/media/%d/%s", id, route), strings.NewReader("value="+value))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if htmx {
		req.Header.Set("HX-Request", "true")
	}
	newRouter(t, d).ServeHTTP(w, req)
	return w
}

// Raising 👍 clears 👎 and the other way round, in one step; the HTMX row shows
// only the new flag highlighted, and its other button raises again. Clearing a
// flag (value=0) touches only that flag. ⚠ stays raised all along.
func TestSetFlag_LikeAndDislikeExclude(t *testing.T) {
	for _, tc := range []struct {
		name, route, column, title          string
		otherRoute, otherColumn, otherTitle string
	}{
		{"👍 clears 👎", "for-dnd", "for_dnd", "За DnD", "for-deletion", "for_deletion", "За изтриване"},
		{"👎 clears 👍", "for-deletion", "for_deletion", "За изтриване", "for-dnd", "for_dnd", "За DnD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := openTestDB(t)
			id := seedOne(t, d)
			raiseFlag(t, d, "wrong_subs", "Movie.mkv")

			// The other flag is raised; raising this one clears it.
			require.Equal(t, http.StatusSeeOther, postFlag(t, d, id, tc.otherRoute, "1", false).Code)
			require.Equal(t, http.StatusSeeOther, postFlag(t, d, id, tc.route, "1", false).Code)
			assert.Equal(t, int64(1), flagValue(t, d, tc.column, id), "value=1 must raise the flag")
			assert.Equal(t, int64(0), flagValue(t, d, tc.otherColumn, id), "raising the flag must clear the other one")
			assert.Equal(t, int64(1), flagValue(t, d, "wrong_subs", id), "⚠ must stay raised")

			// Clearing a lowered flag leaves the raised other one alone.
			require.Equal(t, http.StatusSeeOther, postFlag(t, d, id, tc.otherRoute, "0", false).Code)
			assert.Equal(t, int64(1), flagValue(t, d, tc.column, id), "value=0 must not touch the other flag")
			assert.Equal(t, int64(0), flagValue(t, d, tc.otherColumn, id))
			assert.Equal(t, int64(1), flagValue(t, d, "wrong_subs", id), "⚠ must stay raised")

			// Clearing the raised flag does not bring the other one back.
			require.Equal(t, http.StatusSeeOther, postFlag(t, d, id, tc.route, "0", false).Code)
			assert.Equal(t, int64(0), flagValue(t, d, tc.column, id), "value=0 must clear the flag")
			assert.Equal(t, int64(0), flagValue(t, d, tc.otherColumn, id), "value=0 must not raise the other flag")

			// From a row with the other flag raised, the swapped row shows the change.
			require.Equal(t, http.StatusSeeOther, postFlag(t, d, id, tc.otherRoute, "1", false).Code)
			w := postFlag(t, d, id, tc.route, "1", true)
			require.Equal(t, http.StatusOK, w.Code)
			row := rowParts(t, w.Body.String()).Filter(fmt.Sprintf("#media-%d", id))
			require.Equal(t, 1, row.Length(), "expected the media's row")

			raised := row.Find(fmt.Sprintf("td.actions button.icon-btn[title='%s']", tc.title))
			assert.Contains(t, raised.AttrOr("class", ""), "filter-active", "the new flag must show raised")
			assert.Equal(t, "0", raised.Closest("form").Find("input[name=value]").AttrOr("value", ""),
				"the raised flag's button clears it")

			lowered := row.Find(fmt.Sprintf("td.actions button.icon-btn[title='%s']", tc.otherTitle))
			assert.NotContains(t, lowered.AttrOr("class", ""), "filter-active", "the other flag must show lowered")
			assert.Equal(t, "1", lowered.Closest("form").Find("input[name=value]").AttrOr("value", ""),
				"the lowered flag's button raises it")

			assert.Contains(t, row.Find("td.actions button.icon-btn[title='Грешни субтитри']").AttrOr("class", ""),
				"filter-active", "⚠ must still show raised")

			// From the row above the list (HX-Target: last-started) the response is
			// that row plus the list row out of band; both must show the change.
			t.Run("from the row above the list", func(t *testing.T) {
				d := openTestDB(t)
				id := seedOne(t, d)
				startViaRoute(t, d, id)
				require.Equal(t, http.StatusSeeOther, postFlag(t, d, id, tc.otherRoute, "1", false).Code)

				parts := rowParts(t, postMediaAction(t, d, id, tc.route, "value=1", "last-started"))
				require.Equal(t, 2, parts.Length(), "expected the row above the list and the list row")

				last := parts.Filter("#last-started")
				require.Equal(t, 1, last.Length(), "expected the row above the list")
				_, oob := last.Attr("hx-swap-oob")
				assert.False(t, oob, "the row above the list is the main swap")
				// Bug 36: the row keeps the media the flag was clicked on.
				assert.Equal(t, strconv.FormatInt(id, 10), last.AttrOr("data-media-id", ""),
					"the row above the list must keep the clicked media")

				listRow := parts.Filter(fmt.Sprintf("#media-%d", id))
				require.Equal(t, 1, listRow.Length(), "expected the list row")
				assert.Equal(t, "true", listRow.AttrOr("hx-swap-oob", ""), "the list row is swapped out of band")

				for name, row := range map[string]*goquery.Selection{
					"row above the list": last,
					"list row":           listRow,
				} {
					flagRaisedIn(tc.title)(t, row)
					other := row.Find(fmt.Sprintf("td.actions button.icon-btn[title='%s']", tc.otherTitle))
					require.Equal(t, 1, other.Length(), "%s: expected the %s button", name, tc.otherTitle)
					assert.NotContains(t, other.AttrOr("class", ""), "filter-active", "%s: the other flag must show lowered", name)
					assert.Equal(t, "1", other.Closest("form").Find("input[name=value]").AttrOr("value", ""),
						"%s: the lowered flag's button raises it", name)
				}
			})
		})
	}
}

// ⚠ takes no part in the rule: raising or clearing it leaves 👍 and 👎 alone, and
// 👍 or 👎 being raised or cleared leaves it alone.
func TestSetFlag_WrongSubsStaysIndependent(t *testing.T) {
	for _, tc := range []struct{ route, column string }{
		{"for-dnd", "for_dnd"},
		{"for-deletion", "for_deletion"},
	} {
		t.Run(tc.route, func(t *testing.T) {
			d := openTestDB(t)
			id := seedOne(t, d)

			require.Equal(t, http.StatusSeeOther, postFlag(t, d, id, tc.route, "1", false).Code)
			require.Equal(t, http.StatusSeeOther, postFlag(t, d, id, "wrong-subs", "1", false).Code)
			assert.Equal(t, int64(1), flagValue(t, d, tc.column, id), "raising ⚠ must keep the flag")
			assert.Equal(t, int64(1), flagValue(t, d, "wrong_subs", id))

			require.Equal(t, http.StatusSeeOther, postFlag(t, d, id, "wrong-subs", "0", false).Code)
			assert.Equal(t, int64(1), flagValue(t, d, tc.column, id), "clearing ⚠ must keep the flag")
			assert.Equal(t, int64(0), flagValue(t, d, "wrong_subs", id))

			require.Equal(t, http.StatusSeeOther, postFlag(t, d, id, "wrong-subs", "1", false).Code)
			require.Equal(t, http.StatusSeeOther, postFlag(t, d, id, tc.route, "0", false).Code)
			assert.Equal(t, int64(0), flagValue(t, d, tc.column, id))
			assert.Equal(t, int64(1), flagValue(t, d, "wrong_subs", id), "clearing the flag must keep ⚠")

			require.Equal(t, http.StatusSeeOther, postFlag(t, d, id, tc.route, "1", false).Code)
			assert.Equal(t, int64(1), flagValue(t, d, "wrong_subs", id), "raising the flag must keep ⚠")
		})
	}
}

// 🎲 does not repair dnd=yes with del=yes: its hidden fields come from the list's
// already repaired filters, so only a hand-made POST can send both. No media can
// match both, so nothing is started. With HTMX the flash says so; without it the
// browser goes back to the list, which repairs the pair to 👍 only.
func TestRandomNew_LikeAndDislikeTogether_StartsNothing(t *testing.T) {
	d := openTestDB(t)
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "Liked.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "Disliked.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
		{Filename: "Plain.mkv", FolderRelativePath: "Films", SizeBytes: 3_000_000_000},
	})
	raiseFlag(t, d, "for_dnd", "Liked.mkv")
	raiseFlag(t, d, "for_deletion", "Disliked.mkv")
	r := newRouter(t, d)
	post := func(htmx bool) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/media/random-new/start",
			strings.NewReader("status=all&disk=on&dnd=yes&del=yes"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if htmx {
			req.Header.Set("HX-Request", "true")
		}
		r.ServeHTTP(w, req)
		return w
	}

	w := post(true)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "Няма филми за избор")

	w = post(false)
	require.Equal(t, http.StatusSeeOther, w.Code)

	for _, name := range []string{"Liked.mkv", "Disliked.mkv", "Plain.mkv"} {
		assert.Equal(t, 0, startEventCount(t, d, mediaIDByName(t, d, name)), "%s must not be started", name)
	}

	location := w.Header().Get("Location")
	u, err := url.Parse(location)
	require.NoError(t, err)
	assert.Equal(t, "/", u.Path, "the redirect must lead to the list")
	assert.Equal(t, "yes", u.Query().Get("dnd"), "🎲 passes the pair on unrepaired")
	assert.Equal(t, "yes", u.Query().Get("del"), "🎲 passes the pair on unrepaired")

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, location, nil))
	require.Equal(t, http.StatusOK, w.Code)

	var files []string
	parseBody(t, w.Body.String()).Find("#media-list td.filename button.filename-link").Each(func(_ int, s *goquery.Selection) {
		files = append(files, strings.TrimSpace(s.Text()))
	})
	assert.Equal(t, []string{"Liked.mkv"}, files, "the list repairs the pair to 👍 only")

	dnd, _ := readFlagPrefs(t, d)
	_, _, _, _, _, del := readPrefs(t, d)
	assert.Equal(t, "yes", dnd, "the remembered 👍 filter")
	assert.Equal(t, "all", del, "the remembered 👎 filter must be repaired")
}

// dnd=yes with del=yes can still come from an old address or from the state
// remembered before Bug 33. A parameter in the address beats a remembered one;
// in every other case 👍 stays, like in migration 000010. The repaired pair is
// what the list, the nav bar and ui_prefs get.
func TestIndex_LikeAndDislikeFiltersExclude(t *testing.T) {
	for _, tc := range []struct {
		name, rememberedDnd, rememberedDel, target string
		wantDnd, wantDel                           string
		wantFile                                   string
	}{
		{"both in the address", "all", "all", "/?dnd=yes&del=yes", "yes", "all", "Liked.mkv"},
		{"both in the address, both remembered", "yes", "yes", "/?del=yes&dnd=yes", "yes", "all", "Liked.mkv"},
		{"remembered 👎, 👍 in the address", "all", "yes", "/?dnd=yes", "yes", "all", "Liked.mkv"},
		{"remembered 👍, 👎 in the address", "yes", "all", "/?del=yes", "all", "yes", "Disliked.mkv"},
		{"both remembered", "yes", "yes", "/", "yes", "all", "Liked.mkv"},
		{"both remembered, other parameters in the address", "yes", "yes", "/?subs=all", "yes", "all", "Liked.mkv"},
		// The link of 👎 while 👍 is active: nothing to repair.
		{"remembered 👍, link of 👎", "yes", "all", "/?del=yes&dnd=all", "all", "yes", "Disliked.mkv"},
		// An address that turns a filter off leaves no pair to repair, whatever was
		// remembered: the other filter stays as it was remembered.
		{"both remembered, 👍 off in the address", "yes", "yes", "/?dnd=all", "all", "yes", "Disliked.mkv"},
		{"both remembered, 👎 off in the address", "yes", "yes", "/?del=all", "yes", "all", "Liked.mkv"},
		{"remembered 👎, 👍 off in the address", "all", "yes", "/?dnd=all", "all", "yes", "Disliked.mkv"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := openTestDB(t)
			seedMedia(t, d, []scanner.VideoFile{
				{Filename: "Liked.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
				{Filename: "Disliked.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
				{Filename: "Plain.mkv", FolderRelativePath: "Films", SizeBytes: 3_000_000_000},
			})
			raiseFlag(t, d, "for_dnd", "Liked.mkv")
			raiseFlag(t, d, "for_deletion", "Disliked.mkv")
			_, err := d.Exec("UPDATE ui_prefs SET dnd_filter = ?, del_filter = ? WHERE id = 1", tc.rememberedDnd, tc.rememberedDel)
			require.NoError(t, err)

			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			newRouter(t, d).ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			doc := parseBody(t, w.Body.String())
			var files []string
			doc.Find("#media-list td.filename button.filename-link").Each(func(_ int, s *goquery.Selection) {
				files = append(files, strings.TrimSpace(s.Text()))
			})
			assert.Equal(t, []string{tc.wantFile}, files, "the list must be narrowed by the one filter that stays")

			for _, f := range []struct{ title, want string }{
				{"За DnD", tc.wantDnd},
				{"За изтриване", tc.wantDel},
			} {
				class := doc.Find(fmt.Sprintf(".filter-btns a.filter-btn[title='%s']", f.title)).AttrOr("class", "")
				if f.want == "yes" {
					assert.Contains(t, class, "filter-active", "the %s filter must show active", f.title)
				} else {
					assert.NotContains(t, class, "filter-active", "the %s filter must show inactive", f.title)
				}
			}
			assert.Equal(t, tc.wantDnd, doc.Find("form#search-form input[name=dnd]").AttrOr("value", ""),
				"the search form must re-send the repaired 👍 filter")
			assert.Equal(t, tc.wantDel, doc.Find("form#search-form input[name=del]").AttrOr("value", ""),
				"the search form must re-send the repaired 👎 filter")

			dnd, _ := readFlagPrefs(t, d)
			_, _, _, _, _, del := readPrefs(t, d)
			assert.Equal(t, tc.wantDnd, dnd, "the remembered 👍 filter must be repaired")
			assert.Equal(t, tc.wantDel, del, "the remembered 👎 filter must be repaired")
		})
	}
}

// ---------------------------------------------------------------------------
// Bug 36: прелистване на последните 50 пуснати филма
// ---------------------------------------------------------------------------

// seedStartedABC seeds three media and starts them in the order A, B, C, so the
// history of the row above the list is C (pos 0), B (pos 1), A (pos 2).
func seedStartedABC(t *testing.T, d *sql.DB) (a, b, c int64) {
	t.Helper()
	seedMedia(t, d, []scanner.VideoFile{
		{Filename: "A.mkv", FolderRelativePath: "Films", SizeBytes: 1_000_000_000},
		{Filename: "B.mkv", FolderRelativePath: "Films", SizeBytes: 2_000_000_000},
		{Filename: "C.mkv", FolderRelativePath: "Films", SizeBytes: 3_000_000_000},
	})
	a, b, c = mediaIDByName(t, d, "A.mkv"), mediaIDByName(t, d, "B.mkv"), mediaIDByName(t, d, "C.mkv")
	for _, id := range []int64{a, b, c} {
		startViaRoute(t, d, id)
	}
	return a, b, c
}

// getLastStarted sends GET /last-started with query ("" for none); with htmx it
// does so the way the pager's arrows do.
func getLastStarted(t *testing.T, d *sql.DB, query string, htmx bool) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/last-started"+query, nil)
	if htmx {
		req.Header.Set("HX-Request", "true")
		req.Header.Set("HX-Target", "last-started")
	}
	newRouter(t, d).ServeHTTP(w, req)
	return w
}

// pagedRow returns the row above the list from a /last-started response: its
// only part, swapped as the main target and not out of band.
func pagedRow(t *testing.T, w *httptest.ResponseRecorder) *goquery.Selection {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Type"), "text/html")
	parts := rowParts(t, w.Body.String())
	require.Equal(t, 1, parts.Length(), "expected only the row above the list, got %.200q", w.Body.String())
	row := parts.First()
	require.Equal(t, "last-started", row.AttrOr("id", ""))
	_, oob := row.Attr("hx-swap-oob")
	assert.False(t, oob, "the paged row is the main swap, not out of band")
	return row
}

// assertPager checks the pager ‹ N/M › of the row above the list for the media
// at pos of the count recently started ones (pos -1: not among them). It is the
// last cell, outside td.actions; at either end its arrow is disabled and has no
// hx-get.
func assertPager(t *testing.T, row *goquery.Selection, pos, count int) {
	t.Helper()
	require.True(t, row.Children().Last().Is("td.pager"), "the pager must be the last cell of the row")
	assert.Equal(t, 6, row.Find("td.actions button.icon-btn").Length(), "td.actions keeps only ○ ▶ 👍 👎 ⚠ CC")
	pager := row.Find("td.pager")
	label := pager.Find("span.pager-pos")
	if pos >= 0 {
		assert.Equal(t, fmt.Sprintf("%d/%d", pos+1, count), strings.TrimSpace(label.Text()), "the pager label")
	} else {
		assert.Equal(t, 0, label.Length(), "a media outside the history has no label")
	}
	for _, arrow := range []struct {
		title, icon string
		to          int
		enabled     bool
	}{
		{"По-късно пуснат", "‹", pos - 1, pos > 0},
		{"По-рано пуснат", "›", pos + 1, pos+1 < count},
	} {
		btn := pager.Find(fmt.Sprintf("button.icon-btn[title='%s']", arrow.title))
		require.Equal(t, 1, btn.Length(), "expected the %s arrow", arrow.icon)
		assert.Equal(t, arrow.icon, strings.TrimSpace(btn.Text()))
		assert.Equal(t, "button", btn.AttrOr("type", ""), "%s must not submit a form", arrow.icon)
		assert.Equal(t, 0, btn.Find("span.flag-icon").Length(), "%s is no flag", arrow.icon)
		_, disabled := btn.Attr("disabled")
		hxGet, hasGet := btn.Attr("hx-get")
		if !arrow.enabled {
			assert.True(t, disabled, "%s must be disabled at the end of the history", arrow.icon)
			assert.False(t, hasGet, "a disabled %s has no hx-get", arrow.icon)
			continue
		}
		assert.False(t, disabled, "%s must be enabled", arrow.icon)
		assert.Equal(t, fmt.Sprintf("/last-started?pos=%d", arrow.to), hxGet, "%s pages to pos %d", arrow.icon, arrow.to)
		assert.Equal(t, "closest tr", btn.AttrOr("hx-target", ""))
		assert.Equal(t, "outerHTML", btn.AttrOr("hx-swap", ""))
	}
}

// GET /last-started?pos=N answers the row above the list for the media at
// position N of the history, newest first. Every function of the row — the
// name, the folder and ○ ▶ 👍 👎 ⚠ — belongs to the media it shows.
func TestLastStartedPage_PagesThroughRecent(t *testing.T) {
	d := openTestDB(t)
	a, b, c := seedStartedABC(t, d)

	for pos, want := range []struct {
		name string
		id   int64
	}{{"C.mkv", c}, {"B.mkv", b}, {"A.mkv", a}} {
		t.Run(want.name, func(t *testing.T) {
			row := pagedRow(t, getLastStarted(t, d, fmt.Sprintf("?pos=%d", pos), true))

			assert.Equal(t, strconv.FormatInt(want.id, 10), row.AttrOr("data-media-id", ""), "the row names its media")
			assert.Equal(t, want.name, strings.TrimSpace(row.Find("td.filename button.filename-link").Text()))
			media := fmt.Sprintf("/media/%d/", want.id)
			assert.Equal(t, media+"start", row.Find("td.filename form").AttrOr("hx-post", ""), "the name starts the shown media")
			assert.Equal(t, media+"open-folder", row.Find("td.folder a.folder-link").AttrOr("hx-get", ""), "the folder of the shown media")
			forms := row.Find("td.actions form")
			require.Equal(t, 5, forms.Length(), "expected the ○ ▶ 👍 👎 ⚠ forms")
			forms.Each(func(_ int, f *goquery.Selection) {
				assert.True(t, strings.HasPrefix(f.AttrOr("hx-post", ""), media), "%s must act on the shown media", f.AttrOr("hx-post", ""))
			})
			assertPager(t, row, pos, 3)
		})
	}
}

// A pos outside the history goes to the nearest end; an invalid or missing one
// is 0, the newest start.
func TestLastStartedPage_ClampsPos(t *testing.T) {
	d := openTestDB(t)
	a, _, c := seedStartedABC(t, d)

	for _, tc := range []struct {
		query string
		id    int64
		pos   int
	}{
		{"?pos=-1", c, 0},
		{"?pos=99", a, 2},
		{"?pos=abc", c, 0},
		{"", c, 0},
	} {
		t.Run(cmp.Or(tc.query, "no pos"), func(t *testing.T) {
			row := pagedRow(t, getLastStarted(t, d, tc.query, true))
			assert.Equal(t, strconv.FormatInt(tc.id, 10), row.AttrOr("data-media-id", ""))
			assertPager(t, row, tc.pos, 3)
		})
	}
}

// With nothing started there is no media to page to, so the pager answers 204
// No Content without a body: htmx swaps nothing on 204, and the row stays as it
// is. A failed history read answers the same (see
// TestLastStarted_HistoryUnreadable_KeepsRows), so a database problem never
// hides a shown row.
func TestLastStartedPage_NothingStarted(t *testing.T) {
	d := openTestDB(t)
	seedOne(t, d)

	w := getLastStarted(t, d, "?pos=0", true)

	assert.Equal(t, http.StatusNoContent, w.Code, "nothing to page to")
	assert.Empty(t, w.Body.String(), "a 204 answer has no body")
}

// Without htmx (a typed address or a bookmark) the pager leads to the list.
func TestLastStartedPage_WithoutHTMX_Redirects(t *testing.T) {
	d := openTestDB(t)
	seedStartedABC(t, d)

	w := getLastStarted(t, d, "?pos=1", false)

	assert.Equal(t, http.StatusSeeOther, w.Code)
	assert.Equal(t, "/", w.Header().Get("Location"))
}

// The history holds the 50 distinct media with the newest starts. 52 media are
// started once each (straight into start_events, which is fast) and one of them
// again: it moves to the front without taking a second place, so the two
// oldest fall out.
func TestLastStarted_KeepsFiftyDistinctNewestFirst(t *testing.T) {
	d := openTestDB(t)
	files := make([]scanner.VideoFile, 52)
	for i := range files {
		files[i] = scanner.VideoFile{Filename: fmt.Sprintf("Film%02d.mkv", i+1), FolderRelativePath: "Films", SizeBytes: int64(i+1) * 1_000_000}
	}
	seedMedia(t, d, files)
	ids := make([]int64, len(files))
	for i, f := range files {
		ids[i] = mediaIDByName(t, d, f.Filename)
	}

	// Film01 is started first and Film52 last, then Film10 again.
	tx, err := d.Begin()
	require.NoError(t, err)
	for _, id := range append(slices.Clone(ids), ids[9]) {
		_, err := tx.Exec("INSERT INTO start_events (media_id) VALUES (?)", id)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())

	// Newest first: Film10, Film52 … Film11, Film09 … Film03.
	want := []int64{ids[9]}
	for i := len(ids) - 1; i >= 0 && len(want) < 50; i-- {
		if i != 9 {
			want = append(want, ids[i])
		}
	}
	require.Len(t, want, 50)

	var got []int64
	for pos := range 50 {
		row := pagedRow(t, getLastStarted(t, d, fmt.Sprintf("?pos=%d", pos), true))
		id, err := strconv.ParseInt(row.AttrOr("data-media-id", ""), 10, 64)
		require.NoError(t, err, "pos %d: the row must name its media", pos)
		got = append(got, id)
		assert.Equal(t, fmt.Sprintf("%d/50", pos+1), strings.TrimSpace(row.Find("td.pager span.pager-pos").Text()), "pos %d", pos)
	}
	assert.Equal(t, want, got, "the 50 distinct media with the newest starts, newest first")

	oldest := pagedRow(t, getLastStarted(t, d, "?pos=49", true))
	assert.Equal(t, "Film03.mkv", strings.TrimSpace(oldest.Find("td.filename button.filename-link").Text()),
		"pos 49 is the 50th newest")
	assertPager(t, oldest, 49, 50)

	clamped := pagedRow(t, getLastStarted(t, d, "?pos=50", true))
	assert.Equal(t, strconv.FormatInt(ids[2], 10), clamped.AttrOr("data-media-id", ""), "pos 50 goes back to pos 49")
	assertPager(t, clamped, 49, 50)

	top := getPage(t, d, "/").Find("table.last-started tr#last-started")
	assert.Equal(t, strconv.FormatInt(ids[9], 10), top.AttrOr("data-media-id", ""), "the page starts at the newest start")
	assertPager(t, top, 0, 50)
}

// The functions of the row above the list apply to the media it shows. Paged
// to A (3/3), a status or a flag from that row changes A, and the row stays on
// A at 3/3 instead of going back to the newest start; A's list row follows out
// of band.
func TestMediaActions_FromLastStartedRow_KeepsBrowsedMedia(t *testing.T) {
	for _, action := range mediaActions {
		if action.route == "start" {
			continue // see TestMediaActions_FromLastStartedRow_StartMovesToNewest
		}
		t.Run(action.route, func(t *testing.T) {
			d := openTestDB(t)
			a, _, _ := seedStartedABC(t, d)

			parts := rowParts(t, postMediaAction(t, d, a, action.route, action.form, "last-started"))
			require.Equal(t, 2, parts.Length(), "expected the row above the list and the list row")

			last := parts.First()
			require.Equal(t, "last-started", last.AttrOr("id", ""), "the row above the list comes first")
			_, oob := last.Attr("hx-swap-oob")
			assert.False(t, oob, "the row above the list is the main swap")
			assert.Equal(t, strconv.FormatInt(a, 10), last.AttrOr("data-media-id", ""), "the row stays on the browsed media")
			assert.Equal(t, "A.mkv", strings.TrimSpace(last.Find("td.filename button.filename-link").Text()))
			action.check(t, last)
			assertPager(t, last, 2, 3)

			row := parts.Filter(fmt.Sprintf("#media-%d", a))
			require.Equal(t, 1, row.Length(), "expected A's list row")
			assert.Equal(t, "true", row.AttrOr("hx-swap-oob", ""), "the list row is swapped out of band")
			action.check(t, row)
		})
	}
}

// Starting the shown media from the row above the list (a click on its name)
// makes it the newest start, so the row shows it at 1/3.
func TestMediaActions_FromLastStartedRow_StartMovesToNewest(t *testing.T) {
	d := openTestDB(t)
	a, _, _ := seedStartedABC(t, d)

	parts := rowParts(t, postMediaAction(t, d, a, "start", "", "last-started"))
	require.Equal(t, 2, parts.Length(), "expected the row above the list and the list row")

	last := parts.First()
	require.Equal(t, "last-started", last.AttrOr("id", ""), "the row above the list comes first")
	_, oob := last.Attr("hx-swap-oob")
	assert.False(t, oob, "the row above the list is the main swap")
	assert.Equal(t, strconv.FormatInt(a, 10), last.AttrOr("data-media-id", ""))
	assert.Contains(t, last.Find(".start-info").Text(), "Стартирана 2 пъти")
	assertPager(t, last, 0, 3)

	row := parts.Filter(fmt.Sprintf("#media-%d", a))
	require.Equal(t, 1, row.Length(), "expected A's list row")
	assert.Equal(t, "true", row.AttrOr("hx-swap-oob", ""), "the list row is swapped out of band")
}

// A database problem never breaks the page or hides the row above the list
// (the rule since Bug 32, kept by Bug 36). With the history unreadable — the
// start_events table renamed away — the page still renders, with the empty
// hidden row; an action from the row above the list keeps the clicked media
// there, without a place in the history (no label, both arrows disabled); the
// same action from the list still answers with the list row first; and the
// pager answers 204, on which htmx leaves the shown row as it is.
func TestLastStarted_HistoryUnreadable_KeepsRows(t *testing.T) {
	d := openTestDB(t)
	id := seedOne(t, d)
	startViaRoute(t, d, id)
	_, err := d.Exec("ALTER TABLE start_events RENAME TO start_events_gone")
	require.NoError(t, err)

	t.Run("page", func(t *testing.T) {
		row := getPage(t, d, "/").Find("table.last-started tr#last-started")
		require.Equal(t, 1, row.Length(), "expected the row above the list")
		_, hidden := row.Attr("hidden")
		assert.True(t, hidden, "without a history the row is the empty hidden one")
		assert.Equal(t, 0, row.Find("td").Length())
	})

	t.Run("from the row above the list", func(t *testing.T) {
		parts := rowParts(t, postMediaAction(t, d, id, "for-dnd", "value=1", "last-started"))
		require.Equal(t, 2, parts.Length(), "expected the row above the list and the list row")
		last := parts.First()
		require.Equal(t, "last-started", last.AttrOr("id", ""), "the row above the list comes first")
		_, hidden := last.Attr("hidden")
		assert.False(t, hidden, "the clicked row must not disappear")
		assert.Equal(t, strconv.FormatInt(id, 10), last.AttrOr("data-media-id", ""), "the row keeps the clicked media")
		flagRaisedIn("За DnD")(t, last)
		assertPager(t, last, -1, 0)
	})

	t.Run("from the list", func(t *testing.T) {
		rowID := fmt.Sprintf("media-%d", id)
		parts := rowParts(t, postMediaAction(t, d, id, "for-dnd", "value=1", rowID))
		row := parts.First()
		require.Equal(t, rowID, row.AttrOr("id", ""), "the list row comes first")
		_, oob := row.Attr("hx-swap-oob")
		assert.False(t, oob, "the list row is the main swap")
		flagRaisedIn("За DnD")(t, row)
	})

	t.Run("pager", func(t *testing.T) {
		w := getLastStarted(t, d, "?pos=1", true)
		assert.Equal(t, http.StatusNoContent, w.Code, "htmx swaps nothing on 204, so the shown row stays")
		assert.Empty(t, w.Body.String())
	})
}
