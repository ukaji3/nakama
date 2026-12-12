package main

import (
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestImagesMatchShots keeps the generated images and the shots in step:
// every shot has its image, and every browser-*.png is a shot or one of
// the captures of a real instance.
func TestImagesMatchShots(t *testing.T) {
	t.Parallel()
	dir := filepath.Join("..", "..", "docs", "tutorial", "img")
	// Taken with -capture on a temporary instance (see the package
	// documentation), not by the scenario.
	live := map[string]bool{"browser-code-server.png": true, "browser-kirocrew.png": true}
	want := map[string]bool{}
	for _, sh := range shots {
		want[sh.name+".png"] = true
		f, err := os.Open(filepath.Join(dir, sh.name+".png"))
		if err != nil {
			t.Errorf("shot %s has no image (run make screenshots): %v", sh.name, err)
			continue
		}
		cfg, err := png.DecodeConfig(f)
		_ = f.Close()
		if err != nil {
			t.Errorf("%s.png: %v", sh.name, err)
		} else if cfg.Width < 2200 {
			t.Errorf("%s.png is %d pixels wide, want the 1100 CSS pixels at scale 2", sh.name, cfg.Width)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, "browser-") && strings.HasSuffix(n, ".png") && !want[n] && !live[n] {
			t.Errorf("%s is neither a shot nor a capture of a real instance", n)
		}
	}
}
