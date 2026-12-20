// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"fmt"
	"html"
	"io/fs"
	"net/http"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/i18n"
)

// staticHandler serves the web console: an explicit StaticDir (dev overrides,
// tests) wins; then the embedded build in dist/app; a source-only build falls
// back to the placeholder. The console uses hash routing, so no server-side
// path rewrite is needed — / always serves index.html.
//
// The embedded FS itself lives behind a build split: full builds embed
// dist/, lite builds (go build -tags lite, for constrained nodes) carry no
// frontend at all and serve the lite notice instead — the API still answers.
func staticHandler(staticDir string) http.Handler {
	if staticDir != "" {
		return http.FileServer(http.Dir(staticDir))
	}
	if dist, ok := embeddedDist(); ok {
		// Real build present? Serve it, precompressed: the bundle is the
		// panel's largest transfer and the embedded tree never changes inside
		// the process (see static_gzip.go).
		if _, err := fs.Stat(dist, "dist/app/index.html"); err == nil {
			if sub, err := fs.Sub(dist, "dist/app"); err == nil {
				return gzipAssets(sub)
			}
		}
		// Source checkout without `make web`: the placeholder explains what
		// to do.
		if sub, err := fs.Sub(dist, "dist"); err == nil {
			return http.FileServer(http.FS(sub))
		}
	}
	return liteNoticeHandler()
}

// liteNoticeHandler serves the single-page explanation used when this binary
// carries no embedded console (lite build, or a missing dist).
func liteNoticeHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loc := parseAcceptLanguage(r.Header.Get("Accept-Language"))
		if loc == "" {
			loc = i18n.Detect()
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(renderLiteNoticeHTML(loc)))
	})
}

func parseAcceptLanguage(header string) i18n.Locale {
	for _, part := range strings.Split(header, ",") {
		tag := strings.TrimSpace(strings.SplitN(part, ";", 2)[0])
		if tag == "" {
			continue
		}
		if loc := i18n.Parse(tag); loc != "" {
			return loc
		}
		if base, _, ok := strings.Cut(tag, "-"); ok {
			if loc := i18n.Parse(base); loc != "" {
				return loc
			}
		}
	}
	return ""
}

func renderLiteNoticeHTML(loc i18n.Locale) string {
	title := html.EscapeString(i18n.T(loc, "web.lite.title"))
	return fmt.Sprintf(`<!doctype html>
<html lang="%s"><head><meta charset="utf-8"><title>%s</title>
<style>body{font-family:system-ui,sans-serif;max-width:34em;margin:4em auto;padding:0 1em;color:#333;line-height:1.6}</style>
</head><body>
<h1>%s</h1>
<p>%s</p>
<p>%s</p>
<p>%s</p>
</body></html>
`, html.EscapeString(string(loc)), title, title,
		i18n.T(loc, "web.lite.body1"),
		i18n.T(loc, "web.lite.body2"),
		i18n.T(loc, "web.lite.body3"))
}
