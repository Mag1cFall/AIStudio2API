//go:build bundle_resources

package webui

import (
	"io/fs"

	"github.com/Mag1cFall/AIStudio2API/internal/bundle"
)

func assetFS() fs.FS { return bundle.DirFS("webui") }
