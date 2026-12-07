package skills

import (
	_ "embed"
	"errors"
	"io/fs"
	"slices"
	"sync"

	"github.com/revyl/cli/internal/revstack"
)

// RevstackBundle names the revstack skills as one installable set.
const RevstackBundle = revstack.BundleName

// RevstackManifestFile is the committed pin of the revstack release this CLI
// embeds. Change it only with make bump-revstack.
const RevstackManifestFile = "revstack.json"

//go:embed revstack.json
var revstackManifestJSON []byte

// RevstackState describes the revstack skills this build carries. Stamp is
// nil when the build skipped make revstack and embeds none.
type RevstackState struct {
	Manifest revstack.Manifest
	Stamp    *revstack.Stamp
}

// Embedded reports whether this build carries revstack skills.
func (s RevstackState) Embedded() bool {
	return s.Stamp != nil
}

// SkillNames returns the embedded revstack skill names, sorted, or none.
func (s RevstackState) SkillNames() []string {
	if s.Stamp == nil {
		return []string{}
	}
	names := slices.Clone(s.Stamp.Skills)
	slices.Sort(names)
	return names
}

// Source names where the embedded skills came from, such as
// RevylAI/revstack@v0.1.0, or "" when none are embedded.
func (s RevstackState) Source() string {
	if s.Stamp == nil {
		return ""
	}
	return s.Stamp.Source()
}

var (
	revstackMu     sync.RWMutex
	revstackSource fs.FS = revstack.Embedded()
	revstackCache  *RevstackState
)

// Revstack returns the revstack skills this build embeds.
func Revstack() RevstackState {
	revstackMu.RLock()
	cached := revstackCache
	source := revstackSource
	revstackMu.RUnlock()
	if cached != nil {
		return *cached
	}
	manifest, err := revstack.ParseManifest(revstackManifestJSON)
	if err != nil {
		panic(err)
	}
	state := RevstackState{Manifest: manifest}
	stamp, err := revstack.ReadStamp(source)
	switch {
	case err == nil:
		state.Stamp = &stamp
	case errors.Is(err, fs.ErrNotExist):
	default:
		panic(err)
	}
	revstackMu.Lock()
	revstackCache = &state
	revstackMu.Unlock()
	return state
}

// IsRevstackSkill reports whether name is an embedded revstack skill.
func IsRevstackSkill(name string) bool {
	return slices.Contains(Revstack().SkillNames(), name)
}

func revstackFiles(name string) ([]File, error) {
	revstackMu.RLock()
	source := revstackSource
	revstackMu.RUnlock()
	return packageFiles(source, name)
}
