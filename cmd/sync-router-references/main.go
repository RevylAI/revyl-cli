// Command sync-router-references writes the revyl-cli router skill's
// references/ files from the model-invocable leaf skill packages, so each
// workflow guide keeps one maintained source. With --check it fails instead of
// writing when a reference is stale, missing, or unexpected.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"

	"github.com/revyl/cli/skills"
)

func main() {
	root := flag.String("root", ".", "directory holding skills/")
	check := flag.Bool("check", false, "fail instead of writing when references are stale")
	flag.Parse()
	if err := run(*root, *check); err != nil {
		fmt.Fprintln(os.Stderr, "sync-router-references:", err)
		os.Exit(1)
	}
}

func run(root string, check bool) error {
	skillsDir := filepath.Join(root, "skills")
	want, err := skills.RenderRouterReferences(os.DirFS(skillsDir))
	if err != nil {
		return err
	}
	referenceDir := filepath.Join(skillsDir, skills.RevylCLIName, skills.RouterReferenceDir)
	existing, err := os.ReadDir(referenceDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var problems []string
	for _, entry := range existing {
		name := filepath.ToSlash(filepath.Join(skills.RouterReferenceDir, entry.Name()))
		if _, ok := want[name]; ok {
			continue
		}
		if check {
			problems = append(problems, name+" has no source")
			continue
		}
		if err := os.RemoveAll(filepath.Join(referenceDir, entry.Name())); err != nil {
			return err
		}
	}
	names := make([]string, 0, len(want))
	for name := range want {
		names = append(names, name)
	}
	sort.Strings(names)
	routerPackage, err := os.OpenRoot(filepath.Join(skillsDir, skills.RevylCLIName))
	if err != nil {
		return err
	}
	defer routerPackage.Close()
	for _, name := range names {
		current, readErr := routerPackage.ReadFile(name)
		if readErr == nil && bytes.Equal(current, want[name]) {
			continue
		}
		if check {
			problems = append(problems, name+" is stale")
			continue
		}
		// #nosec G301 -- the router package is tracked source; its directories keep the checkout's normal mode.
		if err := routerPackage.MkdirAll(path.Dir(name), 0o755); err != nil {
			return err
		}
		// #nosec G306 -- generated references are tracked source that every reader of the checkout needs.
		if err := routerPackage.WriteFile(name, want[name], 0o644); err != nil {
			return err
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%v; run make sync-router-references", problems)
	}
	return nil
}
