//go:build !bundle_resources

package aistudio

import _ "embed"

//go:embed gemma3.model.zst
var geminiTokenizerModel []byte

func geminiTokenizerModelBytes() ([]byte, error) { return geminiTokenizerModel, nil }
