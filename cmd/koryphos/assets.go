package main

import (
	"embed"
	"io/fs"
	"os"
	"path/filepath"
)

// GoReleaser sets version at link time. Source builds use the release version here.
var version = "0.1.1"

//go:embed skill
var assets embed.FS

func installSkill(dir string) error {
	files, err := fs.Sub(assets, "skill")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Clean(dir)), 0700); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	return os.CopyFS(dir, files)
}
