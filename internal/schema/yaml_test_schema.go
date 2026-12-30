// Package schema provides CLI and YAML test schema generation.
package schema

// YAMLTestSchema contains the complete YAML test schema documentation for LLMs.
// This is embedded in the schema output to give LLMs everything they need to generate tests.
const YAMLTestSchema = `# Revyl YAML Test Schema - LLM Reference

## Purpose
This document provides a structured, machine-readable reference for generating Revyl YAML tests programmatically.

## Recommended Approach for AI Test Generation

Before writing test YAML, read the app's source code to understand screen structure, UI element labels, state transitions, and user-facing outcomes. This produces better tests than guessing from descriptions.

## Critical Behavior for Test Generation
**IMPORTANT**: When generating tests, DO NOT include manual navigation at the start:
- **Mobile tests**: Automatically open the app at test start
- **Web tests**: Automatically open the Web app's URL in a desktop browser at test start
- Do NOT add an "open_app" block as the first step unless testing a specific app launch scenario

## Test Structure

` + "```yaml" + `
test:
  metadata:
    name: "test-name"           # Required: Test name
    platform: "ios"             # Required: "ios", "android", or "web"
    tags:                       # Optional: Tag names for categorization
      - "smoke"
      - "regression"
  build:
    name: "app-name"            # Required: App name from Revyl
    branch_id: "branch-uuid"   # Optional: saved Revyl branch; omission is Default branch
    build_selection: inherit   # inherit (Automatic: the branch's default build), latest, latest_all_branches, or pinned
    # pinned_build_id: "build-uuid" # Required with pinned; must belong to branch_id
    # pinned_version: "1.0.0"  # Legacy alternative; do not mix with the selector above
  device:                       # Optional: saved device target (mobile only)
    model: "iPhone 16"
    os_version: "iOS 18.5"
    orientation: "portrait"     # portrait or landscape
  variables:                    # Optional: test variables
    username: "testuser"
  env_vars:                     # Optional: org launch variable keys to attach
    - "API_BASE_URL"
  session_profile: smoke-login  # Optional: the test's session profile (see Session Profile)
  blocks:                       # Required: At least one block
    - type: "instructions"
      step_description: "..."
` + "```" + `

Only the keys shown above are read; validation warns about any other key under
` + "`test`" + `, ` + "`build`" + ` or ` + "`device`" + `.

## Device Target

` + "`device`" + ` saves the device a mobile test runs on. ` + "`revyl test create --from-file`" + ` and
` + "`revyl test push`" + ` store it on the test, so runs use it without ` + "`--device-model`" + `.
List valid ` + "`model`" + ` and ` + "`os_version`" + ` pairs with ` + "`revyl device targets`" + `. Omit
` + "`device`" + ` to keep the saved target; a test without one runs on the platform's
default device. There is no ` + "`mobile_targets`" + ` key: use ` + "`device`" + `.

## Session Profile

` + "`session_profile`" + ` saves the test's session profile, the setup Revyl runs before the test
starts. Write a session profile name of this checkout's project, defined under
` + "`session.profiles`" + ` in ` + "`.revyl/config.yaml`" + ` (lowercase letters, digits and dashes, 1 to
64 characters); ` + "`none`" + ` to run the test with no session profile; or
` + "`{project_id: <project UUID>, name: <session profile name>}`" + ` for another project's
session profile. ` + "`revyl test create --from-file`" + ` and ` + "`revyl test push`" + ` save it on the
test, and ` + "`revyl test pull`" + ` writes the saved one back. Deleting the key from a file that
had it clears the saved session profile on the next ` + "`revyl test push`" + `; a file that never
had the key keeps the test's saved session profile.

## Build Selection

New tests use Default branch when no selector is supplied: CLI runs use the detected Git
branch when automatic Git branch detection is enabled in the app's Build branches settings
and that branch has a usable build; otherwise they use the app's default branch. A saved
branch uses its stable ID, so renaming the branch does not break the test. ` + "`inherit`" + ` (Automatic) uses the
branch's default build; ` + "`latest`" + ` uses the branch's newest build, even when the branch
is pinned; ` + "`latest_all_branches`" + ` uses the newest build across all of the app's branches
and takes no branch_id; ` + "`pinned`" + ` fixes the exact build ID. On updates, omitting all
selector keys preserves the saved selection. To reset it, set ` + "`build_selection: inherit`" + `
and remove both IDs. Runs may override selection without editing this file or the saved
test. A legacy ` + "`pinned_version`" + ` alone remains accepted.

## Block Types

### 1. instructions
Execute an action on the app.

` + "```yaml" + `
- type: instructions
  step_description: "Tap the login button"
` + "```" + `

### 2. validation
Assert something is visible or true.

` + "```yaml" + `
- type: validation
  step_description: "Verify the welcome message is displayed"
` + "```" + `

### 3. extraction
Extract a value from the screen into a variable.

` + "```yaml" + `
- type: extraction
  step_description: "Extract the confirmation code from the screen"
  variable_name: "confirmation-code"  # letters, numbers, hyphens, or underscores
` + "```" + `

### 4. manual
Execute a system-level action.

` + "```yaml" + `
# Wait for N seconds
- type: manual
  step_type: wait
  step_description: "3"  # Number of seconds

# Open app (usually not needed - app opens automatically)
- type: manual
  step_type: open_app
  step_description: "com.example.app"  # Optional bundle ID

# Kill app
- type: manual
  step_type: kill_app

# Go to home screen
- type: manual
  step_type: go_home

# Shake the device (opens shake-triggered menus such as a debug menu)
- type: manual
  step_type: shake

# Navigate to URL/deep link
- type: manual
  step_type: navigate
  step_description: "https://example.com/path"

# Set device location
- type: manual
  step_type: set_location
  step_description: "37.7749,-122.4194"  # latitude,longitude

# Set device appearance
- type: manual
  step_type: set_appearance
  step_description: "dark"  # light or dark

# Set device orientation
- type: manual
  step_type: set_orientation
  step_description: "landscape"  # portrait or landscape

# Fold or unfold a foldable device, such as iPhone Duo
- type: manual
  step_type: set_fold_state
  step_description: "unfolded"  # folded or unfolded

# Download a file onto the device (URL)
- type: manual
  step_type: download_file
  step_description: "https://example.com/cert.pem"

# Download a file onto the device (org file by name, from ` + "`revyl file upload`" + `)
- type: manual
  step_type: download_file
  file: "staging-cert.pem"

# Play an uploaded audio clip into the microphone (org file by name; iOS simulator
# and Android emulator; start the app recording first, see the Microphone audio docs)
- type: manual
  step_type: play_audio
  file: "hey-assistant.m4a"

# End the test early
- type: manual
  step_type: end
` + "```" + `

### 5. if (Conditional)
Execute blocks conditionally.

` + "```yaml" + `
- type: if
  condition: "Is the user logged in?"
  then:
    - type: instructions
      step_description: "Tap logout"
  else:
    - type: instructions
      step_description: "Tap login"
` + "```" + `

### 6. while (Loop)
Repeat blocks while condition is true.

` + "```yaml" + `
- type: while
  condition: "Are there more items in the list?"
  body:
    - type: instructions
      step_description: "Scroll down"
    - type: instructions
      step_description: "Tap the next item"
` + "```" + `

### 7. code_execution
Execute a server-side script by org-unique script name.

` + "```yaml" + `
- type: code_execution
  script: "Seed User"
  variable_name: "result"  # Optional: store successful stdout
  timeout_seconds: 120    # Optional: integer 1–300; default 60
` + "```" + `

Only provisioning is retried. Once submitted, the script is never automatically
resubmitted. Stderr stays separate from captured stdout. A failed script follows
the test's fail_fast setting; allowing later steps does not make the test pass.

### 8. module_import
Import a reusable module (group of blocks) by org-unique module name.

Modules are reusable building blocks created via the app UI or CLI.
When a test runs, module_import blocks are expanded into the module's
constituent blocks at execution time.

` + "```yaml" + `
- type: module_import
  module: "Login Flow"
` + "```" + `

Use ` + "`revyl module list`" + ` to find available modules,
or ` + "`revyl module insert <name>`" + ` to generate a ready-to-paste snippet.

## Web Tests

A test with ` + "`platform: \"web\"`" + ` runs against a Web app in a 1280x800 desktop browser.
Its build name must be a Web app. Web tests support instructions, validation,
extraction, if, while, code_execution, and module_import blocks, and only these
manual step types:

` + "```yaml" + `
- type: manual
  step_type: wait
  step_description: "3"

- type: manual
  step_type: navigate
  step_description: "https://example.com/path"

# Go back in the browser history
- type: manual
  step_type: back

- type: manual
  step_type: end
` + "```" + `

Device steps (open_app, kill_app, go_home, shake, set_location, set_appearance,
set_orientation, set_fold_state, set_font_size, pinch, download_file, play_audio)
are mobile-only, and a Web test that uses them is rejected. set_fold_state runs
only on a foldable device, such as iPhone Duo; any other device fails the step.

## Variable System

### Syntax
Variables use double curly braces: ` + "`{{variable-name}}`" + ` or ` + "`{{variable_name}}`" + `

### Local Variables
- **Allowed characters**: letters, numbers, hyphens, underscores
- No spaces or other special characters
- Must not start or end with a hyphen or underscore
- Defined via extraction, code_execution, or the variables: section in YAML
- Resolution order: runtime overrides → local → global (fallback)

### Global Variables (Org-Level Secrets)
Use ` + "`{{global.variable-name}}`" + ` to reference org-wide global variables.

- Values are **never stored in YAML** — only the key reference appears
- Resolved **only** from org-level global variables (no local fallback, no runtime override)
- **Validated at test creation time** — the global variable must exist in your org
- Ideal for credentials, API keys, and shared secrets

` + "```yaml" + `
blocks:
  - type: instructions
    step_description: "Enter {{global.login-email}} in the email field"
  - type: instructions
    step_description: "Enter {{global.login-password}} in the password field"
` + "```" + `

Manage global variables with: ` + "`revyl global var set login-email=user@example.com`" + `

### Usage
Variables must be defined (via extraction or code_execution) before use:

` + "```yaml" + `
blocks:
  # First: Extract the code
  - type: extraction
    step_description: "Extract the OTP code"
    variable_name: "otp-code"

  # Then: Use the variable
  - type: instructions
    step_description: "Enter {{otp-code}} in the verification field"
` + "```" + `

## Best Practices

### 1. Use High-Level Instructions
For complex flows with indeterminism, use descriptive instructions:

` + "```yaml" + `
# Good - handles variations
- type: instructions
  step_description: "Complete the checkout process"

# Bad - too specific, may break
- type: instructions
  step_description: "Tap button at coordinates (150, 300)"
` + "```" + `

### 2. Validate Outcomes, Not Transient States
Validate results, not loading/transition states (spinners, progress text may vanish before capture).

### 3. Use Broad Validations
When exact UI elements are unknown, use flexible descriptions like "success message is shown".

### 4. Use Wait Blocks Sparingly
Steps have built-in retry logic. Only add waits for known significant delays (after kill_app, system-level pauses).

### 5. Negative Validations
Verify errors are NOT shown:

` + "```yaml" + `
- type: validation
  step_description: "Verify no error messages are displayed"
` + "```" + `

## Pre-Generation Checklist

Before generating a test, verify:

1. [ ] Login steps include credentials (or use variables)
2. [ ] All ` + "`{{variables}}`" + ` are extracted before use
3. [ ] Validations describe VISIBLE elements
4. [ ] Instructions are specific enough to be actionable
5. [ ] Test does NOT assume pre-existing app state
6. [ ] Platform is specified (ios, android, or web)
7. [ ] Build name matches a configured app

## Complete Example

` + "```yaml" + `
test:
  metadata:
    name: "login-and-verify-dashboard"
    platform: "ios"
    tags:
      - "smoke"
      - "auth"
  build:
    name: "my-ios-app"
  blocks:
    # Login flow
    - type: instructions
      step_description: "Enter 'testuser@example.com' in the email field"
    
    - type: instructions
      step_description: "Enter 'password123' in the password field"
    
    - type: instructions
      step_description: "Tap the Sign In button"

    # Verify dashboard (built-in retry handles the load time)
    - type: validation
      step_description: "Verify the dashboard screen is displayed"
    
    # Extract user info
    - type: extraction
      step_description: "Extract the user's display name"
      variable_name: "user-name"
    
    # Conditional logout
    - type: if
      condition: "Is there a logout button visible?"
      then:
        - type: instructions
          step_description: "Tap the logout button"
        - type: validation
          step_description: "Verify the login screen is displayed"
` + "```" + `
`

// GetYAMLTestSchema returns the YAML test schema documentation.
//
// Returns:
//   - string: The complete YAML test schema documentation
func GetYAMLTestSchema() string {
	return YAMLTestSchema
}

// YAMLTestSchemaJSON returns a structured JSON representation of the YAML test schema.
//
// Returns:
//   - map[string]interface{}: Structured schema for JSON output
func YAMLTestSchemaJSON() map[string]interface{} {
	return map[string]interface{}{
		"purpose": "Schema for generating YAML test files",
		"criticalBehavior": map[string]interface{}{
			"autoAppOpen":        true,
			"supportedPlatforms": []string{"ios", "android", "web"},
			"webManualStepTypes": []string{"wait", "navigate", "back", "end"},
			"manualStepsOnlyFor": []string{"navigate", "open_app", "kill_app", "go_home", "shake", "wait", "set_location", "set_orientation", "set_appearance", "set_fold_state", "download_file", "play_audio", "end"},
		},
		"device": map[string]interface{}{
			"fields": map[string]string{
				"model":       "string (device model from revyl device targets)",
				"os_version":  "string (OS version compatible with model)",
				"orientation": "portrait or landscape",
			},
			"appliedBy": "revyl test create --from-file and revyl test push save it as the test's device target",
		},
		"sessionProfile": map[string]interface{}{
			"forms": []string{
				"a session profile name of this checkout's project, defined under session.profiles in .revyl/config.yaml",
				"none, to run the test with no session profile",
				"{project_id: <project UUID>, name: <session profile name>}, for another project's session profile",
			},
			"names":     "lowercase letters, digits and dashes, 1 to 64 characters",
			"appliedBy": "revyl test create --from-file and revyl test push save it as the test's session profile; revyl test pull writes the saved one back",
			"omission":  "Deleting the key from a file that had it clears the test's saved session profile on the next revyl test push; a file that never had the key keeps it",
		},
		"optionalSections": []string{"device", "variables", "env_vars", "session_profile"},
		"buildSelection": map[string]interface{}{
			"fields":         []string{"branch_id", "build_selection", "pinned_build_id"},
			"modes":          []string{"inherit", "latest", "latest_all_branches", "pinned"},
			"allBranches":    "latest_all_branches takes no branch_id or pinned_build_id and ignores the detected Git branch",
			"automatic":      "No branch ID: Default branch; CLI runs try their Git branch first only when automatic Git branch detection is enabled in the app's Build branches settings, otherwise use the app default branch",
			"updateOmission": "Omitted selector keys preserve saved settings; explicit inherit with no IDs resets to Default branch",
			"pinned":         "Requires an exact pinned_build_id and its branch_id",
			"legacy":         "pinned_version remains accepted alone; the server verifies older selections that pair it with an exact build against their app, branch and version",
		},
		"blockTypes": map[string]interface{}{
			"instructions": map[string]interface{}{
				"description": "Execute an action on the app",
				"fields": map[string]string{
					"type":             "instructions",
					"step_description": "string (required)",
				},
			},
			"validation": map[string]interface{}{
				"description": "Assert something is visible or true",
				"fields": map[string]string{
					"type":             "validation",
					"step_description": "string (required)",
				},
			},
			"extraction": map[string]interface{}{
				"description": "Extract a value from the screen into a variable",
				"fields": map[string]string{
					"type":             "extraction",
					"step_description": "string (required)",
					"variable_name":    "string (required, letters/numbers/hyphens/underscores)",
				},
			},
			"manual": map[string]interface{}{
				"description": "Execute a system-level action",
				"fields": map[string]string{
					"type":             "manual",
					"step_type":        "enum (required)",
					"step_description": "string (optional, depends on step_type)",
				},
				"stepTypes": []string{"wait", "open_app", "kill_app", "go_home", "shake", "navigate", "set_location", "set_orientation", "set_appearance", "set_fold_state", "download_file", "play_audio", "end"},
				"stepDescriptionFormats": map[string]string{
					"wait":            "Number of seconds (e.g., '3')",
					"open_app":        "Bundle ID for system apps, or omit for installed app",
					"kill_app":        "Not used",
					"go_home":         "Not used",
					"shake":           "Not used",
					"navigate":        "URL or deep link",
					"set_location":    "Latitude,Longitude (e.g., '37.7749,-122.4194')",
					"set_orientation": "portrait or landscape",
					"set_appearance":  "light or dark",
					"set_fold_state":  "folded or unfolded (foldable devices only)",
					"download_file":   "URL or revyl-file:// URI, or use 'file' field with org file name",
					"play_audio":      "Not used; use 'file' field with org audio file name, or 'file_uri' with a revyl-file:// URI",
					"end":             "Not used",
				},
			},
			"if": map[string]interface{}{
				"description": "Execute blocks conditionally",
				"fields": map[string]string{
					"type":      "if",
					"condition": "string (required)",
					"then":      "array of blocks (required)",
					"else":      "array of blocks (optional)",
				},
			},
			"while": map[string]interface{}{
				"description": "Repeat blocks while condition is true",
				"fields": map[string]string{
					"type":      "while",
					"condition": "string (required)",
					"body":      "array of blocks (required)",
				},
			},
			"code_execution": map[string]interface{}{
				"description": "Execute a server-side script",
				"fields": map[string]string{
					"type":            "code_execution",
					"timeout_seconds": "integer 1-300 (optional; default 60)",
					"script":          "string (script name)",
					"variable_name":   "string (optional)",
				},
			},
			"module_import": map[string]interface{}{
				"description": "Import a reusable module (group of blocks) by name",
				"fields": map[string]string{
					"type":   "module_import",
					"module": "string (module name)",
				},
			},
		},
		"variableSystem": map[string]interface{}{
			"localSyntax":         "{{variable-name}} or {{variable_name}}",
			"globalSyntax":        "{{global.variable-name}} or {{global.variable_name}}",
			"namingRules":         "letters, numbers, hyphens, or underscores; no spaces or other special characters",
			"mustDefineBeforeUse": true,
			"globalVariables":     "org-level secrets referenced via {{global.name}}, never stored in YAML, validated at creation time",
		},
		"bestPractices": map[string]interface{}{
			"useHighLevelInstructions":  "For complex flows with indeterminism",
			"validateOutcomesNotStates": "Validate meaningful results, not transient loading/transition states",
			"useBroadValidations":       "When exact UI elements are unknown",
			"useWaitsSparingly":         "Steps have built-in retry. Only add waits for known significant delays (after kill_app, multi-second animations)",
			"negativeValidations":       "Verify errors are NOT shown",
		},
		"preGenerationChecklist": []string{
			"Login steps include credentials",
			"All {{variables}} are extracted before use",
			"Validations describe VISIBLE elements",
			"Instructions are specific enough",
			"Test does NOT assume pre-existing app state",
			"Platform is specified (ios, android, or web)",
		},
	}
}
