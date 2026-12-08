//go:build bundle_resources

package i18n

import (
	"io/fs"

	"github.com/Mag1cFall/AIStudio2API/internal/bundle"
)

func messagesFS() fs.FS { return bundle.DirFS("i18n") }
