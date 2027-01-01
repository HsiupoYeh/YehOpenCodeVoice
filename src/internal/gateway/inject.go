package gateway

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"regexp"
	"strings"
)

const (
	voiceManifest = `<link rel="manifest" href="/__voice/manifest.webmanifest">`
)

var (
	bodyCloseRe = regexp.MustCompile(`(?i)</body\s*>`)
	headCloseRe = regexp.MustCompile(`(?i)</head\s*>`)
)

func voiceScriptTag(rev string) string {
	return `<script src="/__voice/voice.js?v=` + rev + `" data-rev="` + rev + `" defer></script>` +
		`<script src="/__voice/remote.js?v=` + rev + `" data-rev="` + rev + `" defer></script>`
}

// injectVoiceHTML inserts the voice userscript and PWA manifest into an
// OpenCode HTML document. The rev query/attribute lets the browser and service
// worker notice changed front-end files without bumping a version string. It is
// idempotent: pages that already contain /__voice/voice.js are returned
// unchanged.
func injectVoiceHTML(html []byte, rev string) []byte {
	if bytes.Contains(html, []byte("/__voice/voice.js")) {
		return html
	}
	script := []byte(voiceScriptTag(rev))
	// OpenCode may already reference a manifest; do not add a second one.
	headExtra := []byte(voiceManifest)
	if bytes.Contains(bytes.ToLower(html), []byte(`rel="manifest"`)) || bytes.Contains(bytes.ToLower(html), []byte(`rel='manifest'`)) {
		headExtra = nil
	}
	if headExtra != nil {
		if loc := headCloseRe.FindIndex(html); loc != nil {
			out := make([]byte, 0, len(html)+len(headExtra)+32)
			out = append(out, html[:loc[0]]...)
			out = append(out, headExtra...)
			out = append(out, html[loc[0]:]...)
			html = out
		}
	}
	if loc := bodyCloseRe.FindIndex(html); loc != nil {
		out := make([]byte, 0, len(html)+len(script)+8)
		out = append(out, html[:loc[0]]...)
		out = append(out, script...)
		out = append(out, html[loc[0]:]...)
		return out
	}
	return append(html, script...)
}

// decodeBodyIfNeeded returns an uncompressed body for gzip-encoded responses.
// The proxy normally asks upstream for identity encoding; this is only a
// safety net for servers that compress anyway.
func decodeBodyIfNeeded(resp *http.Response) ([]byte, error) {
	var reader io.Reader = resp.Body
	if strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "gzip") {
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		reader = gz
	}
	return io.ReadAll(io.LimitReader(reader, 16<<20))
}
