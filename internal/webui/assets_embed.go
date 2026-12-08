//go:build !bundle_resources

package webui

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var embeddedFS embed.FS

func assetFS() fs.FS { return embeddedFS }
