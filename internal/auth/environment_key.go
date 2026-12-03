package auth

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/revyl/cli/internal/repoprocess"
)

const (
	apiKeyEnvironmentVariable  = "REVYL_API_KEY"
	apiKeyDescriptorVariable   = "REVYL_API_KEY_FD"
	maxEnvironmentAPIKeyLength = 16 << 10
)

// concealedEnvironmentAPIKey holds REVYL_API_KEY once ConcealEnvironmentAPIKey
// has taken it out of the process environment.
var concealedEnvironmentAPIKey struct {
	sync.Mutex
	concealed  bool
	value      string
	configured bool
}

// EnvironmentAPIKey returns REVYL_API_KEY as this process received it and
// whether it was set at all, read from memory once ConcealEnvironmentAPIKey
// has removed it from the environment.
func EnvironmentAPIKey() (value string, configured bool) {
	concealedEnvironmentAPIKey.Lock()
	defer concealedEnvironmentAPIKey.Unlock()
	if concealedEnvironmentAPIKey.concealed {
		return concealedEnvironmentAPIKey.value, concealedEnvironmentAPIKey.configured
	}
	return os.LookupEnv(apiKeyEnvironmentVariable)
}

// EnvironmentAPIKeyValue returns REVYL_API_KEY as EnvironmentAPIKey does, or
// an empty string when it was not set.
func EnvironmentAPIKeyValue() string {
	value, _ := EnvironmentAPIKey()
	return value
}

func environmentAPIKeyConcealed() bool {
	concealedEnvironmentAPIKey.Lock()
	defer concealedEnvironmentAPIKey.Unlock()
	return concealedEnvironmentAPIKey.concealed
}

func rememberEnvironmentAPIKey(value string, configured bool) {
	repoprocess.ConcealValue(value)
	concealedEnvironmentAPIKey.Lock()
	defer concealedEnvironmentAPIKey.Unlock()
	concealedEnvironmentAPIKey.concealed = true
	concealedEnvironmentAPIKey.value = value
	concealedEnvironmentAPIKey.configured = configured
}

// holdsAPIKey reports whether an environment entry's value is the API key,
// whatever the variable is called.
func holdsAPIKey(entry, key string) bool {
	_, value, _ := strings.Cut(entry, "=")
	key = strings.TrimSpace(key)
	return key != "" && strings.TrimSpace(value) == key
}

// newAPIKeyPipe returns the read end of a pipe that already holds value and
// whose write end is closed, so a reader gets value and then end of file.
func newAPIKeyPipe(value string) (*os.File, error) {
	if len(value) > maxEnvironmentAPIKeyLength {
		return nil, errors.New("REVYL_API_KEY is too long to pass to a child process")
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(writer, value); err != nil {
		return nil, errors.Join(err, writer.Close(), reader.Close())
	}
	if err := writer.Close(); err != nil {
		return nil, errors.Join(err, reader.Close())
	}
	return reader, nil
}

// readAPIKeyDescriptor reads the key a parent revyl process wrote to the
// inherited descriptor named by REVYL_API_KEY_FD, then closes it.
func readAPIKeyDescriptor(descriptor string) (string, error) {
	number, err := strconv.Atoi(descriptor)
	if err != nil || number < 3 {
		return "", fmt.Errorf("%s does not name an inherited descriptor", apiKeyDescriptorVariable)
	}
	file := os.NewFile(uintptr(number), "revyl-api-key")
	if file == nil {
		return "", fmt.Errorf("%s does not name an open descriptor", apiKeyDescriptorVariable)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxEnvironmentAPIKeyLength+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxEnvironmentAPIKeyLength {
		return "", errors.New("REVYL_API_KEY from the parent process is too long")
	}
	return string(data), nil
}
