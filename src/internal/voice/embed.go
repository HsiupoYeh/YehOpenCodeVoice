// Package voice embeds the browser-side voice front-end served under
// /__voice/. The heavy sherpa-onnx WASM/model bundle is not embedded here; it
// lives in the installation models\sherpa directory and is served by gateway.
package voice

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"sort"
	"strings"
)

// Version is the Voice module version (browser front-end, service worker and
// worker scripts). It is managed separately from the product version and the
// OpenTunnel module version; bump it only when the Voice module changes.
const Version = "v20270101a"

// shellFiles are the front-end files pre-cached by the service worker. Their
// content hashes make up ShellRev; the browser uses it to notice that the
// cached JS changed without bumping any version string.
var shellFiles = []string{
	"voice.js",
	"remote.js",
	"sherpa-worker.js",
	"opencc-cn2t.js",
	"manifest.webmanifest",
	"icon.svg",
}

//go:embed web/*
var embedded embed.FS

// Assets is the embedded web directory, rooted so that "voice.js" etc. can be
// read directly.
var Assets fs.FS

// AssetHashes maps an embedded asset base name to its lowercase SHA-256 hex.
var AssetHashes map[string]string

// ShellRev is a short content fingerprint over the service worker shell files.
// It changes whenever any of them changes; it is independent of Version.
var ShellRev string

func init() {
	sub, err := fs.Sub(embedded, "web")
	if err != nil {
		panic(err)
	}
	Assets = sub
	AssetHashes = make(map[string]string)
	entries, err := fs.ReadDir(sub, ".")
	if err != nil {
		panic(err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, err := fs.ReadFile(sub, e.Name())
		if err != nil {
			panic(err)
		}
		sum := sha256.Sum256(data)
		AssetHashes[e.Name()] = hex.EncodeToString(sum[:])
	}
	names := append([]string(nil), shellFiles...)
	sort.Strings(names)
	var b strings.Builder
	for _, name := range names {
		b.WriteString(name)
		b.WriteByte(0)
		b.WriteString(AssetHashes[name])
		b.WriteByte('\n')
	}
	rev := sha256.Sum256([]byte(b.String()))
	ShellRev = hex.EncodeToString(rev[:])[:16]
}

// AssetETag returns the strong ETag for an embedded asset, or "" if unknown.
func AssetETag(name string) string {
	h, ok := AssetHashes[name]
	if !ok {
		return ""
	}
	return `"` + h + `"`
}
