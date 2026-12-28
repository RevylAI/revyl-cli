// sync-skills writes every Revyl agent skill a plugin or connector package
// bundles from its one source under integrations/skills/, and each package's
// manifest, README, hosted-server connection and icon from
// integrations/packages.yaml. A skill renders once per host from SKILL.md.tmpl,
// so a host difference lives in the same file as the text every host shares.
// With --check it fails instead of writing when a package copy is stale.
//
// Copies the monorepo's Git ignores are not committed: release and package
// jobs write them with --ignored before they publish, and --check skips them.
// --sources prints each ignored copy's directory beside the source paths it is
// generated from, for the release version bump.
//
// Usage: sync-skills [--check | --ignored | --sources] [--root <revyl-cli dir>]
package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"text/template"

	"github.com/revyl/cli/internal/pinnedskills"
	"gopkg.in/yaml.v3"
)

const (
	sourceDir    = "integrations/skills"
	configPath   = sourceDir + "/skills.yaml"
	packagesPath = "integrations/packages.yaml"
	packagesDir  = "integrations/packages"
	templateExt  = ".tmpl"
	// generatorDir and pinnedDir hold code that shapes the output, so a change
	// there is a change to every uncommitted copy it writes.
	generatorDir = "cmd/sync-skills/"
	pinnedDir    = "internal/pinnedskills/"
)

type host struct {
	Surface string `yaml:"surface"`
	Name    string `yaml:"name"`
	Views   string `yaml:"views"`
	Inside  string `yaml:"inside"`
	Shell   bool   `yaml:"shell"`
}

type output struct {
	Host  string   `yaml:"host"`
	To    string   `yaml:"to"`
	Files []string `yaml:"files"`
	// Pinned names the CLI skill whose pinned-runtime overrides apply.
	Pinned string `yaml:"pinned"`
	// Launcher routes SKILL.md's Revyl commands through the Codex and Claude
	// Code plugin's bundled launcher.
	Launcher bool `yaml:"launcher"`
	// Vars are values the template reads as .Vars, for outputs that differ by
	// more than their host.
	Vars map[string]string `yaml:"vars"`
	// config is the file that declares the output.
	config string
}

type skill struct {
	Source  string   `yaml:"source"`
	Outputs []output `yaml:"outputs"`
}

type skillCopy struct {
	From string `yaml:"from"`
	To   string `yaml:"to"`
}

type config struct {
	Hosts  map[string]host `yaml:"hosts"`
	Skills []skill         `yaml:"skills"`
	Copies []skillCopy     `yaml:"copies"`
}

// pkg is one plugin or connector package; see integrations/packages.yaml.
type pkg struct {
	Name   string `yaml:"name"`
	To     string `yaml:"to"`
	Format string `yaml:"format"`
	Host   string `yaml:"host"`
	Icon   string `yaml:"icon"`
	MCP    struct {
		Path   string `yaml:"path"`
		Server string `yaml:"server"`
		Type   string `yaml:"type"`
		Client string `yaml:"client"`
	} `yaml:"mcp"`
	Skills  []string `yaml:"skills"`
	Install string   `yaml:"install"`
}

type packages struct {
	// Brand is what every package shares; templates read it as .Brand.
	Brand    map[string]any `yaml:"brand"`
	Packages []pkg          `yaml:"packages"`
}

// packageView is what a package template sees.
type packageView struct {
	pkg
	Views       string
	Inside      string
	Brand       map[string]any
	Version     string
	Description string
}

// view is what a SKILL.md.tmpl sees: the host it renders for.
type view struct {
	host
	Host string
	Vars map[string]string
}

type file struct {
	content []byte
	mode    fs.FileMode
	// skill marks a file in a skill directory the generator owns whole.
	skill bool
	// sources are the paths, under revyl-cli/, that the file is generated from.
	sources []string
}

func main() {
	check := flag.Bool("check", false, "fail instead of writing when a committed package copy is stale")
	ignored := flag.Bool("ignored", false, "write only the copies Git ignores, which are generated rather than committed")
	sources := flag.Bool("sources", false, "print each ignored copy's directory and the sources it is generated from")
	root := flag.String("root", ".", "the revyl-cli directory")
	flag.Parse()
	if *check && *ignored || *sources && (*check || *ignored) {
		fmt.Fprintln(os.Stderr, "--check, --ignored and --sources are exclusive")
		os.Exit(2)
	}
	if err := syncSkills(*root, *check, *ignored || *sources, *sources); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func syncSkills(root string, check, onlyIgnored, listSources bool) error {
	cli, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer cli.Close()
	files, err := render(cli)
	if err != nil {
		return err
	}
	all := maps.Clone(files)
	if check || onlyIgnored {
		ignored, err := gitIgnored(root, sortedKeys(files))
		if err != nil {
			return err
		}
		for name := range files {
			if ignored[name] != onlyIgnored {
				delete(files, name)
			}
		}
	}
	if listSources {
		lines := map[string]bool{}
		for name, generated := range files {
			for _, source := range generated.sources {
				lines[path.Dir(name)+"/\t"+source] = true
			}
		}
		fmt.Print(strings.Join(sortedKeys(lines), "\n") + "\n")
		return nil
	}
	if check {
		return checkFiles(cli, files)
	}
	if err := writeFiles(cli, files); err != nil {
		return err
	}
	if onlyIgnored {
		return checkFiles(cli, all)
	}
	return nil
}

// gitIgnored reports which of names, relative to root, Git ignores. It fails
// when Git can't tell, so a release never publishes without the copies.
func gitIgnored(root string, names []string) (map[string]bool, error) {
	cmd := exec.Command("git", "-C", root, "check-ignore", "--stdin")
	cmd.Stdin = strings.NewReader(strings.Join(names, "\n") + "\n")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("git check-ignore: %w", err)
	}
	ignored := map[string]bool{}
	for _, name := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		ignored[name] = true
	}
	return ignored, nil
}

// render returns every generated file, keyed by its path under revyl-cli/.
func render(cli *os.Root) (map[string]file, error) {
	var loaded config
	if err := decodeStrict(cli, configPath, &loaded); err != nil {
		return nil, err
	}
	var shared packages
	if err := decodeStrict(cli, packagesPath, &shared); err != nil {
		return nil, err
	}
	for _, p := range shared.Packages {
		for _, name := range p.Skills {
			index := slices.IndexFunc(loaded.Skills, func(entry skill) bool { return entry.Source == name })
			if index < 0 {
				loaded.Skills = append(loaded.Skills, skill{Source: name})
				index = len(loaded.Skills) - 1
			}
			loaded.Skills[index].Outputs = append(loaded.Skills[index].Outputs, output{Host: p.Host, To: path.Join(p.To, "skills", name), config: packagesPath})
		}
	}
	files := map[string]file{}
	add := func(name string, generated file) error {
		if _, taken := files[name]; taken {
			return fmt.Errorf("%s is generated twice", name)
		}
		files[name] = generated
		return nil
	}
	for _, entry := range loaded.Skills {
		for i := range entry.Outputs {
			entry.Outputs[i].config = cmp.Or(entry.Outputs[i].config, configPath)
		}
		sources, err := readTree(cli, path.Join(sourceDir, entry.Source))
		if err != nil {
			return nil, err
		}
		for _, out := range entry.Outputs {
			target, ok := loaded.Hosts[out.Host]
			if !ok {
				return nil, fmt.Errorf("%s: %s names unknown host %q", configPath, out.To, out.Host)
			}
			data := view{host: target, Host: out.Host, Vars: out.Vars}
			for _, name := range sortedKeys(sources) {
				rendered := strings.TrimSuffix(name, templateExt)
				if len(out.Files) > 0 && !slices.Contains(out.Files, rendered) {
					continue
				}
				content := sources[name].content
				var read []string
				if strings.HasSuffix(name, templateExt) {
					content, err = renderText(cli, path.Join(entry.Source, name), content, data, &read)
					if err != nil {
						return nil, err
					}
				}
				if strings.HasSuffix(rendered, ".md") {
					if out.Pinned != "" {
						if content, err = pinnedskills.Render(path.Join(out.Pinned, rendered), content); err != nil {
							return nil, err
						}
					}
					if out.Launcher && rendered == "SKILL.md" {
						content = pinnedskills.RouteThroughLauncher(content, true)
					}
				}
				inputs := append([]string{path.Join(sourceDir, entry.Source, name), configPath, out.config, generatorDir}, read...)
				if out.Pinned != "" || out.Launcher {
					inputs = append(inputs, pinnedDir)
				}
				generated := file{content: content, mode: sources[name].mode, skill: true, sources: inputs}
				if err := add(path.Join(out.To, rendered), generated); err != nil {
					return nil, err
				}
			}
		}
	}
	for _, entry := range loaded.Copies {
		prefix := entry.From + "/"
		copied := map[string]file{}
		for name, generated := range files {
			if strings.HasPrefix(name, prefix) {
				copied[strings.TrimPrefix(name, prefix)] = generated
			}
		}
		if generated, ok := files[entry.From]; ok {
			copied[""] = generated
		}
		if len(copied) == 0 {
			var err error
			copied, err = readTree(cli, entry.From)
			if err != nil {
				return nil, err
			}
			for name, generated := range copied {
				generated.sources = []string{path.Join(entry.From, name), configPath, generatorDir}
				copied[name] = generated
			}
		}
		for name, generated := range copied {
			generated.skill = true
			if err := add(path.Join(entry.To, name), generated); err != nil {
				return nil, err
			}
		}
	}
	for _, p := range shared.Packages {
		if err := renderPackage(cli, shared.Brand, p, loaded.Hosts, add); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", packagesPath, p.To, err)
		}
	}
	return files, nil
}

func decodeStrict(cli *os.Root, name string, into any) error {
	raw, err := cli.ReadFile(name)
	if err != nil {
		return err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(into); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// renderPackage writes a package's manifest and README from its format, its
// hosted-server connection file and its icon. A manifest keeps the version
// already in it, which the release bump and version increases in a pull
// request set.
func renderPackage(cli *os.Root, shared map[string]any, p pkg, hosts map[string]host, add func(string, file) error) error {
	data := packageView{pkg: p, Brand: shared, Version: "0.1.0"}
	if p.Host != "" {
		target, ok := hosts[p.Host]
		if !ok {
			return fmt.Errorf("unknown host %q", p.Host)
		}
		data.Views, data.Inside = target.Views, target.Inside
	}
	inputs := []string{packagesPath, configPath, generatorDir}
	description, err := renderText(cli, "description", []byte(fmt.Sprint(shared["description"])), data, &inputs)
	if err != nil {
		return err
	}
	install, err := renderText(cli, "install", []byte(p.Install), data, &inputs)
	if err != nil {
		return err
	}
	data.Description, data.Install = string(description), string(install)
	templates := map[string]string{}
	if p.Format != "" {
		dir := path.Join(packagesDir, "formats", p.Format)
		format, err := readTree(cli, dir)
		if err != nil {
			return err
		}
		if len(format) == 0 {
			return fmt.Errorf("unknown format %q", p.Format)
		}
		for name := range format {
			templates[strings.TrimSuffix(name, templateExt)] = path.Join(dir, name)
			if version := manifestVersion(cli, path.Join(p.To, strings.TrimSuffix(name, templateExt))); version != "" {
				data.Version = version
			}
		}
		templates["README.md"] = path.Join(packagesDir, "README.md.tmpl")
	}
	if _, inManifest := templates[p.MCP.Path]; p.MCP.Path != "" && !inManifest {
		templates[p.MCP.Path] = path.Join(packagesDir, "mcp.json.tmpl")
	}
	for _, name := range sortedKeys(templates) {
		source, err := cli.ReadFile(templates[name])
		if err != nil {
			return err
		}
		read := slices.Clone(inputs)
		content, err := renderText(cli, templates[name], source, data, &read)
		if err != nil {
			return err
		}
		if err := add(path.Join(p.To, name), file{content: content, mode: 0o644, sources: append(read, templates[name])}); err != nil {
			return err
		}
	}
	if p.Icon != "" {
		icons, _ := shared["icons"].(map[string]any)
		icon, ok := icons[path.Ext(p.Icon)].(string)
		if !ok {
			return fmt.Errorf("no brand icon ends in %s", path.Ext(p.Icon))
		}
		content, err := cli.ReadFile(icon)
		if err != nil {
			return err
		}
		if err := add(path.Join(p.To, p.Icon), file{content: content, mode: 0o644, sources: append(slices.Clone(inputs), icon)}); err != nil {
			return err
		}
	}
	return nil
}

func manifestVersion(cli *os.Root, name string) string {
	raw, err := cli.ReadFile(name)
	if err != nil {
		return ""
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(raw, &manifest) != nil {
		return ""
	}
	return manifest.Version
}

// renderText renders a template and appends each other file it reads to read.
// Its skillDescription function returns a CLI skill's frontmatter
// description, so a skill can carry another skill's wording without a copy,
// and json writes a value as indented JSON.
func renderText(cli *os.Root, name string, source []byte, data any, read *[]string) ([]byte, error) {
	functions := template.FuncMap{
		"skillDescription": func(skill string) (string, error) {
			*read = append(*read, path.Join("skills", skill, "SKILL.md"))
			return skillDescription(cli, skill)
		},
		"json": func(value any) (string, error) {
			var encoded bytes.Buffer
			encoder := json.NewEncoder(&encoded)
			encoder.SetEscapeHTML(false)
			encoder.SetIndent("  ", "  ")
			err := encoder.Encode(value)
			return strings.TrimSuffix(encoded.String(), "\n"), err
		},
	}
	parsed, err := template.New(name).Option("missingkey=error").Funcs(functions).Parse(string(source))
	if err != nil {
		return nil, err
	}
	var rendered bytes.Buffer
	if err := parsed.Execute(&rendered, data); err != nil {
		return nil, err
	}
	return rendered.Bytes(), nil
}

func skillDescription(cli *os.Root, skill string) (string, error) {
	name := path.Join("skills", skill, "SKILL.md")
	raw, err := cli.ReadFile(name)
	if err != nil {
		return "", err
	}
	frontmatter, _, found := strings.Cut(strings.TrimPrefix(string(raw), "---\n"), "\n---\n")
	var parsed struct {
		Description string `yaml:"description"`
	}
	if !found || yaml.Unmarshal([]byte(frontmatter), &parsed) != nil || parsed.Description == "" {
		return "", fmt.Errorf("%s has no frontmatter description", name)
	}
	return parsed.Description, nil
}

func readTree(cli *os.Root, dir string) (map[string]file, error) {
	tree := map[string]file{}
	err := fs.WalkDir(cli.FS(), dir, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		content, err := fs.ReadFile(cli.FS(), name)
		if err != nil {
			return err
		}
		relative := ""
		if name != dir {
			relative = strings.TrimPrefix(name, dir+"/")
		}
		tree[relative] = file{content: content, mode: info.Mode().Perm() | 0o644}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}
	return tree, nil
}

// ownedDirs are the skill directories the generator writes whole: a file in
// one that it no longer generates is stale.
func ownedDirs(files map[string]file) []string {
	var dirs []string
	for name, generated := range files {
		if !generated.skill {
			continue
		}
		dir := name
		for path.Base(path.Dir(dir)) != "skills" && path.Dir(dir) != "." {
			dir = path.Dir(dir)
		}
		if !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	sort.Strings(dirs)
	return dirs
}

func extraFiles(cli *os.Root, files map[string]file) ([]string, error) {
	var extra []string
	for _, dir := range ownedDirs(files) {
		err := fs.WalkDir(cli.FS(), dir, func(name string, entry fs.DirEntry, err error) error {
			if os.IsNotExist(err) {
				return nil
			}
			if err != nil || entry.IsDir() {
				return err
			}
			if _, ok := files[name]; !ok {
				extra = append(extra, name)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return extra, nil
}

func checkFiles(cli *os.Root, files map[string]file) error {
	var stale []string
	for _, name := range sortedKeys(files) {
		content, err := cli.ReadFile(name)
		if err != nil || !bytes.Equal(content, files[name].content) {
			stale = append(stale, name)
			continue
		}
		if runtime.GOOS != "windows" {
			info, err := cli.Stat(name)
			if err != nil || info.Mode().Perm()&0o111 != files[name].mode&0o111 {
				stale = append(stale, name)
			}
		}
	}
	extra, err := extraFiles(cli, files)
	if err != nil {
		return err
	}
	stale = append(stale, extra...)
	if len(stale) > 0 {
		return fmt.Errorf("skill copies are stale; run make -C revyl-cli sync-skills:\n  %s", strings.Join(stale, "\n  "))
	}
	return nil
}

func writeFiles(cli *os.Root, files map[string]file) error {
	extra, err := extraFiles(cli, files)
	if err != nil {
		return err
	}
	for _, name := range extra {
		if err := cli.Remove(name); err != nil {
			return err
		}
	}
	for _, name := range sortedKeys(files) {
		if err := cli.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			return err
		}
		if err := cli.WriteFile(name, files[name].content, files[name].mode); err != nil {
			return err
		}
		if runtime.GOOS != "windows" {
			if err := cli.Chmod(name, files[name].mode); err != nil {
				return err
			}
		}
	}
	return nil
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
