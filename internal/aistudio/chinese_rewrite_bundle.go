//go:build bundle_resources

package aistudio

import "github.com/Mag1cFall/AIStudio2API/internal/bundle"

func s2tDictBytes() ([]byte, error) { return bundle.ReadFile("s2t_dict.zst") }
