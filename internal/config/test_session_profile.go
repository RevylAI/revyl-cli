package config

import (
	"fmt"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"
)

// TestSessionProfilePick is the session profile a test file names under
// test.session_profile: a session profile name in the file's own project,
// NoSessionProfile, or, with ProjectID set, a session profile name in that
// project. It marshals back in the form its author wrote: a name or none as a
// scalar, a pick with a project as a mapping of project_id and name.
type TestSessionProfilePick struct {
	// Name is a session profile name, or NoSessionProfile.
	Name string

	// ProjectID is the canonical lowercase UUID of the project that defines
	// Name, empty for the test file's own project.
	ProjectID string
}

const testSessionProfileAcceptedFormsText = "a session profile name (lowercase letters, digits and dashes, 1 to 64 characters), none, or {project_id: <project UUID>, name: <session profile name>}"

const testSessionProfileMappingFormText = "the mapping form takes exactly project_id and name, like {project_id: <project UUID>, name: <session profile name>}"

// MarshalYAML writes a pick without a project as a scalar and a pick with one
// as a mapping, so a rewrite keeps the file's form.
func (pick TestSessionProfilePick) MarshalYAML() (interface{}, error) {
	if pick.ProjectID == "" {
		return pick.Name, nil
	}
	return struct {
		ProjectID string `yaml:"project_id"`
		Name      string `yaml:"name"`
	}{ProjectID: pick.ProjectID, Name: pick.Name}, nil
}

// UnmarshalYAML accepts a session profile name, none, or a mapping of exactly
// project_id and name, and rejects every other shape with an error that names
// test.session_profile and the line.
func (pick *TestSessionProfilePick) UnmarshalYAML(node *yaml.Node) error {
	node = dereferenceYAMLAlias(node)
	switch node.Kind {
	case yaml.ScalarNode:
		if node.ShortTag() != "!!str" {
			return fmt.Errorf("test.session_profile at line %d is %s, which isn't a string; set it to %s%s", node.Line, node.Value, testSessionProfileAcceptedFormsText, quotingSuggestionForSessionProfileName(node))
		}
		switch {
		case node.Value == "":
			return fmt.Errorf("test.session_profile at line %d is an empty string; set it to %s, or delete the key to leave the test's session profile unset", node.Line, testSessionProfileAcceptedFormsText)
		case node.Value != NoSessionProfile && !ValidSessionProfileName(node.Value):
			return fmt.Errorf("test.session_profile at line %d is %q, which isn't a valid session profile name; set it to %s", node.Line, node.Value, testSessionProfileAcceptedFormsText)
		}
		*pick = TestSessionProfilePick{Name: node.Value}
		return nil
	case yaml.MappingNode:
		return pick.unmarshalMapping(node)
	case yaml.SequenceNode:
		return fmt.Errorf("test.session_profile at line %d is a list; set it to %s", node.Line, testSessionProfileAcceptedFormsText)
	default:
		return fmt.Errorf("test.session_profile at line %d isn't a name or a mapping; set it to %s", node.Line, testSessionProfileAcceptedFormsText)
	}
}

func (pick *TestSessionProfilePick) unmarshalMapping(node *yaml.Node) error {
	valueByKey := map[string]*yaml.Node{}
	for index := 0; index < len(node.Content); index += 2 {
		key := dereferenceYAMLAlias(node.Content[index])
		if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" {
			return fmt.Errorf("test.session_profile at line %d has a key that isn't a string; %s", key.Line, testSessionProfileMappingFormText)
		}
		if key.Value != "project_id" && key.Value != "name" {
			return fmt.Errorf("test.session_profile at line %d has unknown key %q; %s", key.Line, key.Value, testSessionProfileMappingFormText)
		}
		if _, seen := valueByKey[key.Value]; seen {
			return fmt.Errorf("test.session_profile at line %d sets %s twice; keep one", key.Line, key.Value)
		}
		valueByKey[key.Value] = dereferenceYAMLAlias(node.Content[index+1])
	}
	for _, key := range []string{"project_id", "name"} {
		if valueByKey[key] == nil {
			return fmt.Errorf("test.session_profile at line %d is missing %s; %s", node.Line, key, testSessionProfileMappingFormText)
		}
	}

	projectID := valueByKey["project_id"]
	if projectID.Kind != yaml.ScalarNode || projectID.ShortTag() != "!!str" {
		return fmt.Errorf("test.session_profile.project_id at line %d isn't a string; set it to the UUID of the project that defines the session profile", projectID.Line)
	}
	parsedProjectID, err := uuid.Parse(projectID.Value)
	if err != nil {
		return fmt.Errorf("test.session_profile.project_id at line %d is %q, which isn't a project UUID; set it to the UUID of the project that defines the session profile, in canonical lowercase form like 123e4567-e89b-12d3-a456-426614174000", projectID.Line, projectID.Value)
	}
	if parsedProjectID.String() != projectID.Value {
		return fmt.Errorf("test.session_profile.project_id at line %d is %q; write the project UUID in canonical lowercase form: %s", projectID.Line, projectID.Value, parsedProjectID.String())
	}

	name := valueByKey["name"]
	if name.Kind != yaml.ScalarNode || name.ShortTag() != "!!str" {
		return fmt.Errorf("test.session_profile.name at line %d isn't a string; set it to a session profile name (lowercase letters, digits and dashes, 1 to 64 characters)%s", name.Line, quotingSuggestionForSessionProfileName(name))
	}
	if name.Value == NoSessionProfile {
		return fmt.Errorf("test.session_profile.name at line %d is none, which the mapping form can't name; to run without a session profile, write session_profile: none", name.Line)
	}
	if !ValidSessionProfileName(name.Value) {
		return fmt.Errorf("test.session_profile.name at line %d is %q, which isn't a valid session profile name; use lowercase letters, digits and dashes, 1 to 64 characters", name.Line, name.Value)
	}

	*pick = TestSessionProfilePick{Name: name.Value, ProjectID: projectID.Value}
	return nil
}

// UnmarshalYAML decodes a test definition, rejecting an explicit null
// test.session_profile, which YAML would otherwise decode as an absent key and
// a rewrite would then drop.
func (definition *TestDefinition) UnmarshalYAML(node *yaml.Node) error {
	if sessionProfile := mappingValue(node, "session_profile"); sessionProfile != nil && nodeIsNull(dereferenceYAMLAlias(sessionProfile)) {
		return fmt.Errorf("test.session_profile at line %d is null; delete the key to leave the test's session profile unset, or set it to %s", sessionProfile.Line, testSessionProfileAcceptedFormsText)
	}
	type testDefinitionFields TestDefinition
	return node.Decode((*testDefinitionFields)(definition))
}

// quotingSuggestionForSessionProfileName suggests quoting a value YAML read
// as a number, boolean or date when, as a string, it would be a valid session
// profile name.
func quotingSuggestionForSessionProfileName(node *yaml.Node) string {
	if node.ShortTag() == "!!null" || !ValidSessionProfileName(node.Value) {
		return ""
	}
	return fmt.Sprintf("; to name the session profile %s, quote it: \"%s\"", node.Value, node.Value)
}

func dereferenceYAMLAlias(node *yaml.Node) *yaml.Node {
	if node.Kind == yaml.AliasNode && node.Alias != nil {
		return node.Alias
	}
	return node
}
