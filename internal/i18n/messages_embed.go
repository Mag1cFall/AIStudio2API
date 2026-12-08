//go:build !bundle_resources

package i18n

import (
	"embed"
	"io/fs"
)

//go:embed messages/*.json.gz
var embeddedMessages embed.FS

func messagesFS() fs.FS { return embeddedMessages }
