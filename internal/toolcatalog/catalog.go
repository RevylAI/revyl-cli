package toolcatalog

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

type Parameter struct {
	Type        string     `json:"type"`
	Description string     `json:"description"`
	Format      string     `json:"format,omitempty"`
	Items       *Parameter `json:"items,omitempty"`
	Minimum     *float64   `json:"minimum,omitempty"`
	Maximum     *float64   `json:"maximum,omitempty"`
	MaxLength   int        `json:"maxLength,omitempty"`
	MaxItems    int        `json:"maxItems,omitempty"`
	MinItems    int        `json:"minItems,omitempty"`
	Default     any        `json:"default,omitempty"`
	Enum        []string   `json:"enum,omitempty"`
	repeatsFlag bool
}

type InputSchema struct {
	Type                 string               `json:"type"`
	Properties           map[string]Parameter `json:"properties"`
	Required             []string             `json:"required"`
	AdditionalProperties bool                 `json:"additionalProperties"`
}

type Definition struct {
	Name                string      `json:"name"`
	Description         string      `json:"description"`
	ReadOnly            bool        `json:"read_only"`
	Command             []string    `json:"command"`
	InputSchema         InputSchema `json:"input_schema"`
	ViewRenderer        string      `json:"view_renderer,omitempty"`
	Positionals         []string    `json:"-"`
	OptionalPositionals []string    `json:"-"`
	FixedArguments      []string    `json:"-"`
}

type Spec struct {
	Name, Command, Description   string
	Flags, Required, Positionals []string
	OptionalPositionals          []string
	FixedArguments               []string
	Write                        bool
	Defaults                     map[string]any
}

func Build(root *cobra.Command, specs []Spec) ([]Definition, error) {
	definitions := make([]Definition, 0, len(specs))
	for _, spec := range specs {
		path := strings.Fields(spec.Command)
		command, remaining, err := root.Find(path)
		if err != nil || len(remaining) != 0 || command.RunE == nil {
			return nil, fmt.Errorf("tool %s has no executable command", spec.Name)
		}
		properties := map[string]Parameter{}
		for _, name := range spec.Flags {
			flag := command.Flags().Lookup(name)
			if flag == nil {
				flag = command.InheritedFlags().Lookup(name)
			}
			if flag == nil {
				return nil, fmt.Errorf("tool %s has unknown flag %s", spec.Name, name)
			}
			parameter := Parameter{Description: flag.Usage}
			switch flag.Value.Type() {
			case "string", "duration":
				parameter.Type = "string"
				parameter.MaxLength = 4000
			case "bool":
				parameter.Type = "boolean"
			case "int":
				parameter.Type = "integer"
			case "float64":
				parameter.Type = "number"
			case "stringSlice", "stringArray":
				parameter.Type = "array"
				parameter.Items = &Parameter{Type: "string", MaxLength: 500}
				parameter.MaxItems = 20
				parameter.repeatsFlag = flag.Value.Type() == "stringArray"
			default:
				return nil, fmt.Errorf("tool %s has unsupported flag %s", spec.Name, name)
			}
			key := strings.ReplaceAll(name, "-", "_")
			parameter.Default = spec.Defaults[key]
			if spec.Name == "reports.inspect" {
				switch name {
				case "field-version":
					parameter.MaxLength = 64
				case "section":
					parameter.Enum = []string{"overview", "steps", "actions", "field"}
				case "id-kind":
					parameter.Enum = []string{"execution", "session"}
				case "status":
					parameter.Enum = []string{"passed", "failed", "warning", "running", "pending"}
				}
			}
			switch name {
			case "platform":
				parameter.Enum = []string{"ios", "android", "web"}
			case "kind":
				parameter.Enum = []string{"html", "file"}
			case "direction":
				parameter.Enum = []string{"both", "in", "out"}
			case "surface-scope":
				parameter.Enum = []string{"all", "app", "app+system", "app+external"}
			case "range":
				parameter.Enum = []string{"recent", "1d", "7d", "30d", "all"}
			case "group":
				parameter.Enum = []string{"time", "device", "launch", "runs"}
			case "launch", "a-launch", "b-launch":
				parameter.Items.MaxLength = 4400
				parameter.MaxItems = 8
			case "partition-values":
				parameter.MaxItems = 8
			}
			if name == "step-id" || name == "action-id" || name == "session-id" || name == "app" || name == "branch-id" || name == "observation" || name == "report-id" || name == "test-id" || name == "client-request-id" || name == "base-build" || name == "head-build" || name == "conversation" {
				parameter.Format = "uuid"
			}
			if name == "app" {
				parameter.Description = "App id (UUID) from an apps.list result; apps.list finds an app by name"
			}
			if name == "text" && strings.HasPrefix(spec.Name, "slack.") {
				parameter.MaxLength = 11800
			}
			if name == "reports" {
				parameter.MaxItems = 5
				parameter.MinItems = 1
				parameter.Items.Format = "uuid"
			}
			if parameter.Type == "integer" || parameter.Type == "number" {
				minimum, maximum := 0.0, 86400.0
				if name == "limit" || name == "tail" {
					minimum, maximum = 1, 100
				}
				if name == "limit" && spec.Name == "slack.list_channels" {
					maximum = 999
				}
				if name == "page" {
					minimum, maximum = 1, 10000
				}
				if name == "context" {
					maximum = 20
				}
				if name == "offset" {
					maximum = 100000
					if spec.Name == "reports.inspect" {
						maximum = 100000000
					}
				}
				if name == "explorers" {
					minimum, maximum = 1, 100
				}
				if name == "expiration-hours" {
					minimum, maximum = 1, 876000
				}
				parameter.Minimum, parameter.Maximum = &minimum, &maximum
			}
			properties[key] = parameter
		}
		for _, key := range append(append([]string{}, spec.Positionals...), spec.OptionalPositionals...) {
			parameter := Parameter{Type: "string", Description: key, MaxLength: 500}
			if strings.HasSuffix(key, "_id") {
				parameter.Format = "uuid"
			}
			properties[key] = parameter
		}
		required := append([]string{}, spec.Positionals...)
		required = append(required, spec.Required...)
		definitions = append(definitions, Definition{Name: spec.Name, Description: spec.Description, ReadOnly: !spec.Write, Command: path, InputSchema: InputSchema{Type: "object", Properties: properties, Required: required}, ViewRenderer: viewRenderers[spec.Name], Positionals: spec.Positionals, OptionalPositionals: spec.OptionalPositionals, FixedArguments: spec.FixedArguments})
	}
	sort.Slice(definitions, func(i, j int) bool { return definitions[i].Name < definitions[j].Name })
	return definitions, nil
}

func (d Definition) parameterDefault(key string, parameter Parameter, input map[string]any) any {
	if key == "all_branches" && d.Name == "builds.list" {
		if branch, ok := input["branch"].(string); ok && branch != "" {
			return nil
		}
	}
	if key == "children" && d.Name == "agents.wait" {
		if _, ok := input["agent_run_id"]; !ok {
			return true
		}
	}
	if key == "build" && strings.HasPrefix(d.Name, "atlas.") {
		if branchID, ok := input["branch_id"].(string); ok && branchID != "" {
			return nil
		}
	}
	return parameter.Default
}

func (d Definition) Arguments(input map[string]any) ([]string, error) {
	for key := range input {
		if _, ok := d.InputSchema.Properties[key]; !ok {
			return nil, fmt.Errorf("unknown parameter %q; use tools describe %s", key, d.Name)
		}
	}
	values := map[string]any{}
	for key, parameter := range d.InputSchema.Properties {
		value, present := input[key]
		if !present {
			value = d.parameterDefault(key, parameter, input)
		}
		if value != nil {
			if err := validate(parameter, value); err != nil {
				return nil, &ParameterError{Parameter: key, Err: err}
			}
			values[key] = value
		} else if present {
			return nil, fmt.Errorf("parameter %s cannot be null", key)
		}
	}
	for _, key := range d.InputSchema.Required {
		value, ok := values[key]
		if !ok {
			return nil, fmt.Errorf("required parameter %s is missing", key)
		}
		if text, ok := value.(string); ok && strings.TrimSpace(text) == "" {
			return nil, fmt.Errorf("required parameter %s is empty", key)
		}
	}
	if d.Name == "agents.wait" {
		_, oneRun := values["agent_run_id"]
		children, _ := values["children"].(bool)
		if oneRun == children {
			return nil, fmt.Errorf("pass agent_run_id to wait for one agent run, or children: true (the default without agent_run_id) to wait for everything the calling run started, not both")
		}
	}
	if timeout, ok := values["wait_timeout"].(string); ok && d.Name == "agents.wait" {
		duration, err := time.ParseDuration(timeout)
		if err != nil || duration < 0 || duration > 55*time.Second {
			return nil, fmt.Errorf("wait_timeout must be a duration from 0s to 55s, such as 30s")
		}
	}
	if (d.Name == "reports.logs" || d.Name == "sessions.logs") && (input["limit"] != nil || input["offset"] != nil) {
		if input["tail"] != nil {
			return nil, fmt.Errorf("use limit/offset or tail, not both")
		}
		delete(values, "tail")
		if input["limit"] == nil {
			values["limit"] = 80
		}
	}
	args := append([]string{}, d.Command...)
	args = append(args, "--json")
	args = append(args, d.FixedArguments...)
	positionalKeys := append(append([]string{}, d.Positionals...), d.OptionalPositionals...)
	positionals := map[string]bool{}
	for _, key := range positionalKeys {
		positionals[key] = true
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		if !positionals[key] {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	launchStdin := false
	for _, key := range keys {
		if _, ok := launchStdinPrefixes[key]; ok {
			if !launchStdin {
				args = append(args, "--launch-stdin")
				launchStdin = true
			}
			continue
		}
		flag := "--" + strings.ReplaceAll(key, "_", "-")
		value := values[key]
		var encoded string
		switch v := value.(type) {
		case string:
			encoded = v
		case bool:
			encoded = strconv.FormatBool(v)
		case json.Number:
			encoded = v.String()
		case float64:
			encoded = strconv.FormatFloat(v, 'f', -1, 64)
		case int:
			encoded = strconv.Itoa(v)
		case []any:
			parts := make([]string, len(v))
			for i, item := range v {
				parts[i] = item.(string)
			}
			if d.InputSchema.Properties[key].repeatsFlag {
				for _, part := range parts {
					args = append(args, flag+"="+part)
				}
				continue
			}
			var buffer bytes.Buffer
			writer := csv.NewWriter(&buffer)
			_ = writer.Write(parts)
			writer.Flush()
			encoded = strings.TrimSuffix(buffer.String(), "\n")
		default:
			return nil, fmt.Errorf("unsupported parameter %s", key)
		}
		args = append(args, flag+"="+encoded)
	}
	positionalArguments := []string{}
	for _, key := range positionalKeys {
		if value, ok := values[key].(string); ok {
			positionalArguments = append(positionalArguments, value)
		}
	}
	if len(positionalArguments) > 0 {
		args = append(args, "--")
		args = append(args, positionalArguments...)
	}
	return args, nil
}

var launchStdinPrefixes = map[string]string{"launch": "", "a_launch": "a:", "b_launch": "b:"}

// LaunchStdin renders launch-variable terms as the --launch-stdin lines that
// Arguments selects, so their values never reach argv.
func LaunchStdin(input map[string]any) (string, bool) {
	lines := []string{}
	for _, key := range []string{"launch", "a_launch", "b_launch"} {
		terms, ok := input[key].([]any)
		if !ok {
			continue
		}
		for _, term := range terms {
			if text, ok := term.(string); ok {
				lines = append(lines, launchStdinPrefixes[key]+text)
			}
		}
	}
	return strings.Join(lines, "\n"), len(lines) > 0
}

// ParameterError is an argument that fails its parameter's schema, such as a
// name where the schema takes a UUID.
type ParameterError struct {
	Parameter string
	Err       error
}

func (e *ParameterError) Error() string { return "parameter " + e.Parameter + ": " + e.Err.Error() }

func (e *ParameterError) Unwrap() error { return e.Err }

func validate(parameter Parameter, value any) error {
	switch parameter.Type {
	case "string":
		v, ok := value.(string)
		if !ok {
			return fmt.Errorf("expected string")
		}
		if utf8.RuneCountInString(v) > parameter.MaxLength || strings.ContainsRune(v, 0) {
			return fmt.Errorf("string is too long or contains NUL")
		}
		if len(parameter.Enum) > 0 {
			found := false
			for _, choice := range parameter.Enum {
				if v == choice {
					found = true
				}
			}
			if !found {
				return fmt.Errorf("expected one of %s", strings.Join(parameter.Enum, ", "))
			}
		}
		if parameter.Format == "uuid" {
			if id, err := uuid.Parse(v); err != nil || id.String() != v {
				return fmt.Errorf("expected canonical UUID from a previous result")
			}
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("expected boolean")
		}
	case "integer", "number":
		var n float64
		switch v := value.(type) {
		case json.Number:
			var err error
			n, err = v.Float64()
			if err != nil {
				return fmt.Errorf("expected number")
			}
		case int:
			n = float64(v)
		case float64:
			n = v
		default:
			return fmt.Errorf("expected number")
		}
		if parameter.Type == "integer" && n != float64(int64(n)) {
			return fmt.Errorf("expected integer")
		}
		if parameter.Minimum != nil && n < *parameter.Minimum {
			return fmt.Errorf("number must be at least %g", *parameter.Minimum)
		}
		if parameter.Maximum != nil && n > *parameter.Maximum {
			return fmt.Errorf("number must be at most %g", *parameter.Maximum)
		}
	case "array":
		items, ok := value.([]any)
		if !ok {
			return fmt.Errorf("expected array")
		}
		if len(items) > parameter.MaxItems || len(items) < parameter.MinItems {
			return fmt.Errorf("expected %d to %d items", parameter.MinItems, parameter.MaxItems)
		}
		for _, item := range items {
			if err := validate(*parameter.Items, item); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unsupported schema type")
	}
	return nil
}
