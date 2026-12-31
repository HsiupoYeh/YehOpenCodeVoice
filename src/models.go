package main

import (
	"archive/tar"
	"compress/bzip2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"yehopencodevoice/internal/tunnel"
)

const modelsArchiveURL = "https://github.com/k2-fsa/sherpa-onnx/releases/download/v2.0.4/sherpa-onnx-wasm-2.0.4-vad-asr-sense-voice-int8-silero-vad.tar.bz2"

// bundleFileNames are the files the voice worker / gateway require in
// <root>\models\sherpa. They come from the official sherpa-onnx v2.0.4
// single-threaded VAD+ASR WASM demo bundle (SenseVoice int8 + Silero VAD).
var bundleFileNames = []string{
	"sherpa-onnx-online-stream.js",
	"sherpa-onnx-asr.js",
	"sherpa-onnx-vad.js",
	"sherpa-onnx-wasm-main-vad-asr.js",
	"sherpa-onnx-wasm-main-vad-asr.wasm",
	"sherpa-onnx-wasm-main-vad-asr.data",
}

type bundleFileSizes struct {
	file string
	min  int64
}

// bundleExpected is the single source of truth for the minimum sizes of the
// six WASM model files. build.bat mirrors these thresholds in its read-only
// model check and fails the build when a file is missing or too small.
// This list is never used to auto-download during the build.
var bundleExpected = []bundleFileSizes{
	{"sherpa-onnx-online-stream.js", 2000},
	{"sherpa-onnx-asr.js", 50000},
	{"sherpa-onnx-vad.js", 10000},
	{"sherpa-onnx-wasm-main-vad-asr.js", 80000},
	{"sherpa-onnx-wasm-main-vad-asr.wasm", 14000000},
	{"sherpa-onnx-wasm-main-vad-asr.data", 230000000},
}

func modelsSherpaDir(paths tunnel.Paths) string {
	if v := strings.TrimSpace(os.Getenv("YEHOPENCODEVOICE_MODELS")); v != "" {
		return filepath.Join(v, "sherpa")
	}
	return filepath.Join(paths.Root, "models", "sherpa")
}

// modelsReady reports whether the bundle is already complete in dir.
func modelsReady(dir string) bool {
	for _, want := range bundleExpected {
		st, err := os.Stat(filepath.Join(dir, want.file))
		if err != nil || st.IsDir() || st.Size() < want.min {
			return false
		}
	}
	return true
}

// downloadModels is the developer-only manual recovery tool behind
// --download-models (and --download-models --force). It is NOT part of
// build.bat: builds must fail when models are missing or undersized.
// It downloads the official sherpa-onnx WASM model bundle into
// <root>\models\sherpa using only the Go standard library (bzip2 + tar), then
// verifies the expected files. No Python / 7-Zip / external tar is needed.
func downloadModels(paths tunnel.Paths, force bool) error {
	dir := modelsSherpaDir(paths)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("建立模型目錄失敗：%w", err)
	}
	if !force && modelsReady(dir) {
		fmt.Println("模型已就緒：", dir)
		return nil
	}
	wanted := make(map[string]bool, len(bundleFileNames))
	for _, n := range bundleFileNames {
		wanted[n] = true
	}
	client := &http.Client{Timeout: 30 * time.Minute}
	fmt.Println("下載 sherpa-onnx v2.0.4 WASM 模型包（約 159 MB 壓縮、解壓後約 256 MB）…")
	fmt.Println("來源：", modelsArchiveURL)
	req, err := http.NewRequest(http.MethodGet, modelsArchiveURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", tunnel.AppName+"/"+tunnel.Version)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("下載模型包失敗：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("下載模型包失敗：HTTP %d", resp.StatusCode)
	}
	fmt.Printf("已開始下載（Content-Length: %d bytes）…\n", resp.ContentLength)

	// Wrap the body to print coarse progress during the compressed download.
	pr := &progressReader{r: resp.Body}
	tr := tar.NewReader(bzip2.NewReader(pr))
	extracted := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("解壓模型包失敗：%w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		name := filepath.Base(hdr.Name)
		if !wanted[name] {
			continue
		}
		dst := filepath.Join(dir, name)
		tmp := dst + ".part"
		f, err := os.Create(tmp)
		if err != nil {
			return err
		}
		n, err := io.Copy(f, tr)
		cerr := f.Close()
		if err != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("寫入 %s 失敗：%w", name, err)
		}
		if cerr != nil {
			_ = os.Remove(tmp)
			return cerr
		}
		if err := os.Rename(tmp, dst); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		extracted[name] = true
		fmt.Printf("  已解壓 %-46s %10.1f MB\n", name, float64(n)/1048576)
	}
	if !modelsReady(dir) {
		var missing []string
		for _, n := range bundleFileNames {
			if !extracted[n] {
				missing = append(missing, n)
			}
		}
		return fmt.Errorf("模型包內容不完整（缺少：%s）", strings.Join(missing, ", "))
	}
	fmt.Println("模型已就緒：", dir)
	return nil
}

// progressReader prints download progress every 8 MiB.
type progressReader struct {
	r        io.Reader
	loaded   int64
	nextMark int64
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.loaded += int64(n)
	if p.nextMark == 0 {
		p.nextMark = 8 << 20
	}
	if p.loaded >= p.nextMark {
		fmt.Printf("  已下載 %.1f MB…\n", float64(p.loaded)/1048576)
		p.nextMark = p.loaded + 8<<20
	}
	return n, err
}
