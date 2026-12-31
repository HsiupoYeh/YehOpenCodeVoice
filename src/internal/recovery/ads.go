package recovery

import (
	"bytes"
	"image/png"
	"os"
	"path/filepath"
)

const (
	// AdDirName is the fixed folder (next to config, data and logs) that holds
	// the verification-page ad images. The installer places the default images
	// there and removes the whole folder on uninstall.
	AdDirName = "ads"

	maxAdFileBytes = 8 << 20
)

// AdSpec describes one fixed ad image slot. Only these exact filenames are
// accepted; users replace the artwork by overwriting the same-named PNG.
type AdSpec struct {
	Name   string
	Width  int
	Height int
	DPR    string
}

// AdSpecs is ordered from the smallest (1x) to the largest (3x) density.
var AdSpecs = []AdSpec{
	{Name: "ad-320x180.png", Width: 320, Height: 180, DPR: "1x"},
	{Name: "ad-480x270.png", Width: 480, Height: 270, DPR: "1.5x"},
	{Name: "ad-640x360.png", Width: 640, Height: 360, DPR: "2x"},
	{Name: "ad-960x540.png", Width: 960, Height: 540, DPR: "3x"},
}

// AdDir returns the ad image folder for an installation root.
func AdDir(root string) string {
	return filepath.Join(root, AdDirName)
}

// AdSpecByName returns the fixed spec for name, if it is one of AdSpecs.
func AdSpecByName(name string) (AdSpec, bool) {
	for _, spec := range AdSpecs {
		if spec.Name == name {
			return spec, true
		}
	}
	return AdSpec{}, false
}

// AdInfo reports what is currently stored in one fixed ad image slot.
type AdInfo struct {
	Spec   AdSpec
	Exists bool
	Valid  bool
	Width  int
	Height int
}

func decodeAd(data []byte) (int, int, bool) {
	if len(data) == 0 || len(data) > maxAdFileBytes {
		return 0, 0, false
	}
	if !bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		return 0, 0, false
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 8192 || cfg.Height > 8192 {
		return 0, 0, false
	}
	if _, err := png.Decode(bytes.NewReader(data)); err != nil {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

// InspectAd checks one fixed ad image slot without exposing arbitrary paths.
func InspectAd(adsDir, name string) AdInfo {
	spec, ok := AdSpecByName(name)
	if !ok {
		return AdInfo{}
	}
	info := AdInfo{Spec: spec}
	if adsDir == "" {
		return info
	}
	path := filepath.Join(adsDir, name)
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return info
	}
	info.Exists = true
	if st.Size() <= 0 || st.Size() > maxAdFileBytes {
		return info
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return info
	}
	w, h, valid := decodeAd(data)
	if !valid {
		return info
	}
	info.Valid = true
	info.Width = w
	info.Height = h
	return info
}

// ReadAd reads one fixed ad image. It returns false for any other filename,
// a missing/oversized file or data that is not a decodable PNG.
func ReadAd(adsDir, name string) ([]byte, bool) {
	if _, ok := AdSpecByName(name); !ok || adsDir == "" {
		return nil, false
	}
	path := filepath.Join(adsDir, name)
	st, err := os.Stat(path)
	if err != nil || st.IsDir() || st.Size() <= 0 || st.Size() > maxAdFileBytes {
		return nil, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	if _, _, ok := decodeAd(data); !ok {
		return nil, false
	}
	return data, true
}

// AvailableAds lists the fixed ad images that currently exist and are valid,
// in ascending density order.
func AvailableAds(adsDir string) []string {
	out := make([]string, 0, len(AdSpecs))
	for _, spec := range AdSpecs {
		if InspectAd(adsDir, spec.Name).Valid {
			out = append(out, spec.Name)
		}
	}
	return out
}
