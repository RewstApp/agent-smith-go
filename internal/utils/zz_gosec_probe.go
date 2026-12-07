package utils

import "os"

// ProbeRead is a temporary probe proving the gosec gate fails (sc-143990);
// the next commit removes it.
func ProbeRead(p string) ([]byte, error) {
	return os.ReadFile(p)
}
