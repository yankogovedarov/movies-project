package vlc

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// Sub is an external subtitle file of a media.
type Sub struct {
	Name string // path relative to the media's folder
	Path string // full path

	extra   []string // the words after the media's name, e.g. ["bg", "forced"]
	matches bool     // the file name contains the media's name
	exact   bool     // the file name is the media's name
}

// Choice says which subtitles VLC starts with. The zero value leaves it to VLC.
type Choice struct {
	File string // full path of a subtitle file
	None bool   // no subtitles
}

var (
	subExts    = []string{".srt", ".sub", ".idx", ".ass", ".ssa", ".vtt", ".smi"}
	subFolders = []string{"subs", "subtitles"} // the subfolders VLC searches too

	bulgarianMarkers = []string{"bg", "bul", "bulgarian"}
	englishMarkers   = []string{"en", "eng", "english"}
)

// words splits a file name without its extension the way VLC compares names:
// lower case, letters and digits only.
func words(filename string) []string {
	base := strings.TrimSuffix(filename, filepath.Ext(filename))
	return strings.FieldsFunc(strings.ToLower(base), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// indexWords returns where sub starts in s, or -1.
func indexWords(s, sub []string) int {
	if len(sub) == 0 {
		return -1
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		if slices.Equal(s[i:i+len(sub)], sub) {
			return i
		}
	}
	return -1
}

// FindSubs returns the subtitle files named after the media, from its folder and
// the subfolders VLC searches (Bug 38). When none has the media's name it returns
// all of them, so that a badly named file can still be chosen by hand; PickSub
// never picks those. An unreadable subfolder is reported in the error next to
// the files that were found.
func FindSubs(mediaPath string) ([]Sub, error) {
	dir := filepath.Dir(mediaPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	media := words(filepath.Base(mediaPath))

	subs := subsIn(dir, "", entries, media)
	var errs []error
	for _, e := range entries {
		if !e.IsDir() || !slices.Contains(subFolders, strings.ToLower(e.Name())) {
			continue
		}
		inner, err := os.ReadDir(filepath.Join(dir, e.Name()))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		subs = append(subs, subsIn(dir, e.Name(), inner, media)...)
	}

	if slices.ContainsFunc(subs, func(s Sub) bool { return s.matches }) {
		subs = slices.DeleteFunc(subs, func(s Sub) bool { return !s.matches })
	}
	return subs, errors.Join(errs...)
}

// subsIn returns the subtitle files among entries of the folder dir\rel. A .sub
// with an .idx next to it is one VobSub pair, listed as the .idx.
func subsIn(dir, rel string, entries []os.DirEntry, media []string) []Sub {
	idx := make(map[string]bool)
	for _, e := range entries {
		if name := strings.ToLower(e.Name()); strings.HasSuffix(name, ".idx") {
			idx[strings.TrimSuffix(name, ".idx")] = true
		}
	}

	var subs []Sub
	for _, e := range entries {
		lower := strings.ToLower(e.Name())
		if e.IsDir() || !slices.Contains(subExts, filepath.Ext(lower)) {
			continue
		}
		if base, ok := strings.CutSuffix(lower, ".sub"); ok && idx[base] {
			continue
		}
		name := filepath.Join(rel, e.Name())
		s := Sub{Name: name, Path: filepath.Join(dir, name)}
		w := words(e.Name())
		if i := indexWords(w, media); i >= 0 {
			s.matches = true
			s.exact = len(w) == len(media)
			s.extra = w[i+len(media):]
		}
		subs = append(subs, s)
	}
	return subs
}

// PickSub chooses among several subtitle files of a media (Bug 38): a Bulgarian
// one, then the one with exactly the media's name (it has no language marker,
// and it is what VLC would take), then an English one. Otherwise, and with fewer
// than two files, it returns false and VLC decides.
func PickSub(subs []Sub) (Sub, bool) {
	if len(subs) < 2 {
		return Sub{}, false
	}
	if s, ok := pickMarked(subs, bulgarianMarkers); ok {
		return s, true
	}
	if i := slices.IndexFunc(subs, func(s Sub) bool { return s.exact }); i >= 0 {
		return subs[i], true
	}
	return pickMarked(subs, englishMarkers)
}

// pickMarked returns the file with one of the language markers after the media's
// name. The one with the fewest extra words wins, so "Film.bg.srt" comes before
// "Film.bg.forced.srt".
func pickMarked(subs []Sub, markers []string) (Sub, bool) {
	best := -1
	for i, s := range subs {
		marked := slices.ContainsFunc(s.extra, func(w string) bool { return slices.Contains(markers, w) })
		if marked && (best < 0 || len(s.extra) < len(subs[best].extra)) {
			best = i
		}
	}
	if best < 0 {
		return Sub{}, false
	}
	return subs[best], true
}

// Args returns VLC's arguments for playing a media with the chosen subtitles.
// Options starting with ":" apply only to the file before them.
func Args(mediaPath string, c Choice) []string {
	switch {
	case c.None:
		// Selecting a track that does not exist, unlike --no-spu, leaves the
		// embedded subtitles available in VLC's menu.
		return []string{mediaPath, ":no-sub-autodetect-file", ":sub-track-id=2147483647"}
	case c.File != "":
		// VLC 3 drops the chosen file when its autodetection finds it too and
		// another file sorts before it, and then plays that other one. So the
		// autodetection is off, and VLC's menu has only the chosen file.
		return []string{mediaPath, ":no-sub-autodetect-file", ":sub-file=" + c.File}
	default:
		return []string{mediaPath}
	}
}
