//go:build !unix

package mcpserver

import "os"

func openReadOnlyNoBlock(path string) (*os.File, error) {
	return os.Open(path)
}
