package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestBundle(t *testing.T) {
	for exe, want := range map[string]string{
		"/Applications/Cloud-Drive-X.app/Contents/MacOS/cdx": "/Applications/Cloud-Drive-X.app",
		"/opt/homebrew/Cellar/cdx/0.1.1/bin/cdx":             "",
	} {
		if got := bundle(exe); got != want {
			t.Errorf("%s: %q", exe, got)
		}
	}
}

func TestUpdateRefusesAnAppFromSomeoneElse(t *testing.T) {
	app := filepath.Join(t.TempDir(), "Cloud-Drive-X.app")
	if err := os.MkdirAll(filepath.Join(app, "Contents", "MacOS"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(app, "Contents", "Info.plist"), []byte(`<plist version="1.0"><dict><key>CFBundleShortVersionString</key><string>9.9.9</string></dict></plist>`), 0o644)
	if checkApp(context.Background(), app, "9.9.9") == nil {
		t.Error("an unsigned app was accepted")
	}
}
