package auth

import "os"

func processRecord() ([]byte, error) {
	return os.ReadFile("/proc/self/environ")
}
