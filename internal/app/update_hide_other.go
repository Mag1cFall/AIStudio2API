//go:build !desktop && !windows

package app

func hideReplacedFile(string) error {
	return nil
}
