package api

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"sync"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
)

//go:embed computer_schema_generated.json
var computerValidationSchema []byte

type computerSchemaEntry struct {
	once     sync.Once
	resolved *jsonschema.Resolved
	err      error
}

var computerSchemaEntries = map[string]*computerSchemaEntry{
	"ComputerReport":                     {},
	"ComputerReportDetail":               {},
	"ComputerCommandResponse":            {},
	"ComputerExecStreamEventLine":        {},
	"ComputerATIFTrajectory":             {},
	"ComputerRunListResponse":            {},
	"ComputerRunSummary":                 {},
	"ComputerPerformanceReport":          {},
	"ComputerHostingCapability":          {},
	"ComputerInferenceEndpoint":          {},
	"ComputerRelatedSessionListResponse": {},
	"ComputerSkuListResponse":            {},
	"PersistentComputerStatus":           {},
	"ComputerSSHConnection":              {},
}

func resolveComputerSchema(name string) (*jsonschema.Resolved, bool, error) {
	entry, ok := computerSchemaEntries[name]
	if !ok {
		return nil, false, nil
	}
	entry.once.Do(func() {
		var schema jsonschema.Schema
		if err := json.Unmarshal(computerValidationSchema, &schema); err != nil {
			entry.err = err
			return
		}
		schema.Ref = "#/$defs/" + name
		entry.resolved, entry.err = schema.Resolve(nil)
	})
	return entry.resolved, true, entry.err
}

func warmComputerResponseSchema(name string) {
	go func() {
		_, _, _ = resolveComputerSchema(name)
	}()
}

func validateComputerResponseSchema(body []byte, name string) error {
	if !utf8.Valid(body) {
		return errComputerResponse
	}
	schema, ok, err := resolveComputerSchema(name)
	if err != nil {
		return errors.New("computer response schema could not be loaded")
	}
	if !ok {
		return errComputerResponse
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(body))
	if decoder.Decode(&value) != nil {
		return errComputerResponse
	}
	if schema.Validate(value) != nil {
		return errComputerResponse
	}
	return nil
}
