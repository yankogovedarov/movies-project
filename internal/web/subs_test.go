package web_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yankogovedarov/movie-tracker/internal/db"
	"github.com/yankogovedarov/movie-tracker/internal/web"
)

const fakeVLC = `C:\fake\vlc.exe`

// subsFixture is Films\Movie.mkv (seedOne) on a disk with the given subtitle
// files next to it.
type subsFixture struct {
	db   *sql.DB
	id   int64
	dir  string
	rec  *launchRecorder
	do   func(method, target, form string, headers ...string) *httptest.ResponseRecorder
	path string
}

func newSubsFixture(t *testing.T, subs ...string) *subsFixture {
	t.Helper()
	d := openTestDB(t)
	root := t.TempDir()
	f := &subsFixture{db: d, id: seedOne(t, d), dir: filepath.Join(root, "Films"), rec: &launchRecorder{}}
	f.path = filepath.Join(f.dir, "Movie.mkv")
	require.NoError(t, os.MkdirAll(f.dir, 0o755))
	for _, s := range subs {
		require.NoError(t, os.WriteFile(filepath.Join(f.dir, s), []byte("x"), 0o644))
	}
	r := newRouterWithHandlers(t, &web.Handlers{DB: d, DiskRoot: root, VLCPath: fakeVLC, Launcher: f.rec.launch})
	f.do = func(method, target, form string, headers ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	return f
}

func (f *subsFixture) startURL() string { return fmt.Sprintf("/media/%d/start", f.id) }

func TestStart_SeveralSubs_PassesBulgarian(t *testing.T) {
	for _, target := range []string{"media", "random"} {
		t.Run(target, func(t *testing.T) {
			f := newSubsFixture(t, "Movie.bg.srt", "Movie.ara.srt", "Movie.en.srt")
			u := f.startURL()
			if target == "random" {
				u = "/media/random-new/start"
			}
			f.do(http.MethodPost, u, "")
			require.Len(t, f.rec.calls, 1)
			assert.Equal(t, []string{fakeVLC, f.path, ":no-sub-autodetect-file", ":sub-file=" + filepath.Join(f.dir, "Movie.bg.srt")}, f.rec.calls[0])
		})
	}
}

func TestStart_SingleSub_LeavesItToVLC(t *testing.T) {
	f := newSubsFixture(t, "Movie.en.srt")
	f.do(http.MethodPost, f.startURL(), "")
	require.Len(t, f.rec.calls, 1)
	assert.Equal(t, []string{fakeVLC, f.path}, f.rec.calls[0])
}

func TestStart_ChosenSubs(t *testing.T) {
	f := newSubsFixture(t, "Movie.bg.srt", "Movie.ara.srt")
	f.do(http.MethodPost, f.startURL(), url.Values{"subs": {"Movie.ara.srt"}}.Encode())
	f.do(http.MethodPost, f.startURL(), url.Values{"subs": {":none"}}.Encode())
	require.Len(t, f.rec.calls, 2)
	assert.Equal(t, []string{fakeVLC, f.path, ":no-sub-autodetect-file", ":sub-file=" + filepath.Join(f.dir, "Movie.ara.srt")}, f.rec.calls[0])
	assert.Equal(t, []string{fakeVLC, f.path, ":no-sub-autodetect-file", ":sub-track-id=2147483647"}, f.rec.calls[1])
}

// Only a file the menu offers can be passed to VLC, and a refused start leaves
// no trace in the history.
func TestStart_UnknownSubs_IsRefusedWithoutRecording(t *testing.T) {
	f := newSubsFixture(t, "Movie.srt")
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, "..", "outside.srt"), []byte("x"), 0o644))
	for _, subs := range []string{"gone.srt", `..\outside.srt`, filepath.Join(f.dir, "Movie.srt")} {
		w := f.do(http.MethodPost, f.startURL(), url.Values{"subs": {subs}}.Encode())
		assert.Equal(t, http.StatusBadRequest, w.Code, subs)
	}
	assert.Empty(t, f.rec.calls)
	m, err := db.New(f.db).GetMediaByID(context.Background(), f.id)
	require.NoError(t, err)
	assert.Equal(t, "new", m.CurrentStatus)
	s, err := db.FetchSingleMediaStats(context.Background(), f.db, f.id)
	require.NoError(t, err)
	assert.Zero(t, s.StartCount)
}

// From the menu the main swap empties the menu, so both rows are out of band.
func TestStart_FromSubsMenu_BothRowsOOB(t *testing.T) {
	f := newSubsFixture(t)
	w := f.do(http.MethodPost, f.startURL(), "subs=%3Anone", "HX-Request", "true", "HX-Target", "subs-menu")
	assert.Equal(t, http.StatusOK, w.Code)
	doc := parseBody(t, "<table>"+w.Body.String()+"</table>")
	assert.Equal(t, 2, doc.Find("tr").Length())
	assert.Equal(t, 2, doc.Find("tr[hx-swap-oob='true']").Length())
	assert.Equal(t, 1, doc.Find(fmt.Sprintf("tr#media-%d", f.id)).Length())
	assert.Equal(t, 1, doc.Find("tr#last-started").Length())
}

func TestSubsMenu_ListsFilesAndNone(t *testing.T) {
	f := newSubsFixture(t, "Movie.bg.srt", "Movie.en.srt")
	w := f.do(http.MethodGet, fmt.Sprintf("/media/%d/subs", f.id), "")
	require.Equal(t, http.StatusOK, w.Code)
	doc := parseBody(t, w.Body.String())
	assert.Contains(t, doc.Text(), "Movie.mkv")

	var values []string
	doc.Find("form").Each(func(_ int, s *goquery.Selection) {
		assert.Equal(t, f.startURL(), s.AttrOr("hx-post", ""))
		assert.Equal(t, "#subs-menu", s.AttrOr("hx-target", ""))
		values = append(values, s.Find("input[name=subs]").AttrOr("value", ""))
	})
	assert.Equal(t, []string{"Movie.bg.srt", "Movie.en.srt", ":none"}, values)
	assert.Contains(t, doc.Text(), "Без субтитри")
}

func TestSubsMenu_MissingFolder_OffersNone(t *testing.T) {
	f := newSubsFixture(t)
	require.NoError(t, os.RemoveAll(f.dir))
	w := f.do(http.MethodGet, fmt.Sprintf("/media/%d/subs", f.id), "")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, 1, parseBody(t, w.Body.String()).Find("form").Length())
}

func TestSubsMenu_UnknownMedia_404(t *testing.T) {
	f := newSubsFixture(t)
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/media/9999/subs", "").Code)
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/media/abc/subs", "").Code)
}

func TestIndex_SubsButton_InBothRows(t *testing.T) {
	f := newSubsFixture(t)
	f.do(http.MethodPost, f.startURL(), "")
	doc := parseBody(t, f.do(http.MethodGet, "/", "").Body.String())
	for _, row := range []string{fmt.Sprintf("tr#media-%d", f.id), "tr#last-started"} {
		b := doc.Find(row + " td.actions button[title='Субтитри']")
		require.Equal(t, 1, b.Length(), row)
		assert.Equal(t, fmt.Sprintf("/media/%d/subs", f.id), b.AttrOr("hx-get", ""))
		assert.Equal(t, "#subs-menu", b.AttrOr("hx-target", ""))
	}
	assert.Equal(t, 1, doc.Find("dialog#subs-dialog #subs-menu").Length())
}
