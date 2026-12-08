//go:build !bundle_resources

package aistudio

import _ "embed"

//go:embed s2t_dict.zst
var s2tDictZst []byte

func s2tDictBytes() ([]byte, error) { return s2tDictZst, nil }
