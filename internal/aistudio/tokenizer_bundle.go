//go:build bundle_resources

package aistudio

import "github.com/Mag1cFall/AIStudio2API/internal/bundle"

func geminiTokenizerModelBytes() ([]byte, error) { return bundle.ReadFile("gemma3.model.zst") }
