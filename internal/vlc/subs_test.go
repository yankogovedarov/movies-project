package vlc_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yankogovedarov/movie-tracker/internal/vlc"
)

// mediaWithFiles creates an empty folder with the given files (paths relative
// to it) and returns the path of media in it.
func mediaWithFiles(t *testing.T, media string, files ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, f := range append([]string{media}, files...) {
		p := filepath.Join(dir, f)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o644))
	}
	return filepath.Join(dir, media)
}

func names(subs []vlc.Sub) []string {
	out := []string{}
	for _, s := range subs {
		out = append(out, s.Name)
	}
	return out
}

func TestFindSubs(t *testing.T) {
	tests := []struct {
		name  string
		media string
		files []string
		want  []string
	}{
		{"none", "Film.mkv", []string{"readme.txt", "poster.jpg"}, []string{}},
		{"same name", "Film.2020.mkv", []string{"Film.2020.srt"}, []string{"Film.2020.srt"}},
		{"separators and case are ignored", "Film.2020.mkv", []string{"film_2020.SRT"}, []string{"film_2020.SRT"}},
		{"cyrillic name", "Гадкая сестра_2025.mkv", []string{"Гадкая сестра_2025_eng.srt", "Гадкая сестра_2025_rus.srt"},
			[]string{"Гадкая сестра_2025_eng.srt", "Гадкая сестра_2025_rus.srt"}},
		{"subfolders", "Film.mkv", []string{`Subs\Film.bg.srt`, `Subtitles\Film.en.srt`, `Other\Film.srt`},
			[]string{`Subs\Film.bg.srt`, `Subtitles\Film.en.srt`}},
		{"sub with idx is one entry", "Film.mkv", []string{"Film.sub", "Film.idx"}, []string{"Film.idx"}},
		{"sub without idx stays", "Film.mkv", []string{"Film.sub"}, []string{"Film.sub"}},
		{"matching names hide the others", "Film.S01E01.mkv", []string{"Film.S01E01.srt", "Film.S01E10.srt"}, []string{"Film.S01E01.srt"}},
		{"names match whole words only", "Film 1.mkv", []string{"Film 1.srt", "Film 10.srt"}, []string{"Film 1.srt"}},
		{"no matching name offers all", "Film.mkv", []string{"b.srt", "a.srt"}, []string{"a.srt", "b.srt"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := vlc.FindSubs(mediaWithFiles(t, tt.media, tt.files...))
			require.NoError(t, err)
			assert.Equal(t, tt.want, names(got))
		})
	}
}

func TestFindSubs_MissingFolder(t *testing.T) {
	got, err := vlc.FindSubs(filepath.Join(t.TempDir(), "gone", "Film.mkv"))
	assert.Error(t, err)
	assert.Empty(t, got)
}

func TestPickSub(t *testing.T) {
	tests := []struct {
		name  string
		media string
		files []string
		want  string // "" = VLC decides
	}{
		{"none", "Film.mkv", nil, ""},
		{"a single file is left to VLC", "Film.mkv", []string{"Film.bg.srt"}, ""},
		{"bulgarian first", "Film.mkv", []string{"Film.srt", "Film.en.srt", "Film.bg.srt"}, "Film.bg.srt"},
		{"bracketed marker", "Film.mkv", []string{"Film_[ara].srt", "Film_[bul].srt", "Film_[eng].srt"}, "Film_[bul].srt"},
		{"unmarked exact name before english", "Film.mkv", []string{"Film.en.srt", "Film.srt"}, "Film.srt"},
		{"english when nothing better", "Film.mkv", []string{"Film_[ara].srt", "Film_[eng].srt"}, "Film_[eng].srt"},
		{"unknown languages are left to VLC", "Film.mkv", []string{"Film_[ara].srt", "Film_[ger].srt"}, ""},
		{"a marker in the media name does not count", "Film.BG.mkv", []string{"Film.BG.ger.srt", "Film.BG.en.srt"}, "Film.BG.en.srt"},
		{"plain beats forced", "Film.mkv", []string{"Film.bg.forced.srt", "Film.bg.srt"}, "Film.bg.srt"},
		{"files of other media are never picked", "Film.mkv", []string{"Other.bg.srt", "Other.en.srt"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			subs, err := vlc.FindSubs(mediaWithFiles(t, tt.media, tt.files...))
			require.NoError(t, err)
			got, ok := vlc.PickSub(subs)
			assert.Equal(t, tt.want != "", ok)
			assert.Equal(t, tt.want, got.Name)
		})
	}
}

func TestArgs(t *testing.T) {
	const media = `E:\Films\Film.mkv`
	assert.Equal(t, []string{media}, vlc.Args(media, vlc.Choice{}))
	assert.Equal(t, []string{media, ":no-sub-autodetect-file", `:sub-file=E:\Films\Film.bg.srt`},
		vlc.Args(media, vlc.Choice{File: `E:\Films\Film.bg.srt`}))
	assert.Equal(t, []string{media, ":no-sub-autodetect-file", ":sub-track-id=2147483647"},
		vlc.Args(media, vlc.Choice{None: true}))
}
