package revstack

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
)

// bundleFileMode is the mode of every extracted file; the skills package
// installs revstack files with the same mode.
const bundleFileMode fs.FileMode = 0o644

// WriteBundle replaces everything in bundleDir except its .gitignore with
// skills and their stamp. It stages inside bundleDir and moves the stamp in
// last, through an os.Root on bundleDir, so no name can reach outside it and
// an interrupted run leaves no stamp claiming a partial bundle.
func WriteBundle(bundleDir string, skills Skills, stamp Stamp) error {
	stamp.Skills = skills.Names()
	root, err := os.OpenRoot(bundleDir)
	if err != nil {
		return err
	}
	defer root.Close()
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}
	staged := ".stage-" + hex.EncodeToString(suffix)
	if err := root.Mkdir(staged, 0o750); err != nil {
		return err
	}
	defer func() { _ = root.RemoveAll(staged) }()
	for name, files := range skills {
		for relative, content := range files {
			destination := path.Join(staged, name, relative)
			if err := root.MkdirAll(path.Dir(destination), 0o750); err != nil {
				return err
			}
			if err := root.WriteFile(destination, content, bundleFileMode); err != nil {
				return err
			}
		}
	}
	encoded, err := json.MarshalIndent(stamp, "", "  ")
	if err != nil {
		return err
	}
	if err := root.WriteFile(path.Join(staged, StampFile), append(encoded, '\n'), bundleFileMode); err != nil {
		return err
	}
	if err := root.Remove(StampFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == ".gitignore" || entry.Name() == staged {
			continue
		}
		if err := root.RemoveAll(entry.Name()); err != nil {
			return fmt.Errorf("clear %s: %w", entry.Name(), err)
		}
	}
	for _, name := range stamp.Skills {
		if err := root.Rename(path.Join(staged, name), name); err != nil {
			return err
		}
	}
	return root.Rename(path.Join(staged, StampFile), StampFile)
}
