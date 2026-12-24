package codegen

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pulumi/pulumi/pkg/v3/codegen/pcl"
	"github.com/pulumi/pulumi/sdk/v3/go/common/encoding"
	"github.com/pulumi/pulumi/sdk/v3/go/common/workspace"
)

const (
	// SDKsFile maps the Blood packages a program uses to the folders they come from, so that
	// `pulumi install` can copy them into the workspace. Blood only builds packages inside it.
	SDKsFile = "pulumi-sdks.json"
	// CoreVersion is the version of the Blood `pulumi` package.
	CoreVersion = "0.1.0"
	coreRepo    = "https://github.com/pierskarsenbarg/pulumi-language-blood.git"

	caps = "[.Clock, .Env, .Fs, .Net, .Process, .Random, .Scheduler, .Stdio]"
)

// The access that Blood's `http` package needs. Only the root of a workspace can grant it.
const workspaceFile = `// Written by pulumi-language-blood.
Workspace {
    members: [".", "sdks/*"]
    grants: [
        Grant { via: ["http", "schedule"], caps: [.Clock] }
        Grant { via: ["http", "tls"], caps: [.Fs] }
        Grant { via: ["http", "tls.io"], caps: [.Fs, .Net] }
    ]
}
`

func dep(name string) string {
	return fmt.Sprintf("        Dep { name: %q, caps: %s }\n", name, caps)
}

func sdkManifest(name, version string, deps []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Package {\n    name: %q\n    version: %q\n    caps: %s\n    deps: [\n", name, version, caps)
	for _, d := range append([]string{"pulumi"}, deps...) {
		b.WriteString(dep(d))
	}
	b.WriteString("    ]\n}\n")
	return b.String()
}

func appManifest(deps []string) string {
	var b strings.Builder
	b.WriteString("Package {\n    name: \"app\"\n    entry: \"app.main\"\n    deps: [\n")
	for _, d := range deps {
		b.WriteString(dep(d))
	}
	b.WriteString("    ]\n}\n")
	return b.String()
}

// AddDependency adds an SDK to a program's package.blood, unless it's there already.
func AddDependency(manifest, name string) (string, error) {
	if strings.Contains(manifest, fmt.Sprintf("name: %q", name)) {
		return manifest, nil
	}
	i := strings.Index(manifest, "    deps: [")
	if i < 0 {
		return "", fmt.Errorf("package.blood has no `deps: [` line to add %s to", name)
	}
	i += len("    deps: [")
	return manifest[:i] + "\n" + strings.TrimSuffix(dep(name), "\n") + manifest[i:], nil
}

// CoreSource says where to fetch the `pulumi` package if there's no local copy.
func CoreSource() (url, ref, dir string) { return coreRepo, "sdk/v" + CoreVersion, "sdk/pulumi" }

// GenerateProject writes a program and everything needed to build it.
func GenerateProject(dir string, project workspace.Project, program *pcl.Program, local map[string]string) error {
	files, diags, err := GenerateProgram(program)
	if err != nil {
		return err
	}
	if diags.HasErrors() {
		return diags
	}

	at := dir
	if project.Main != "" {
		at = filepath.Join(dir, project.Main)
	}
	project.Runtime = workspace.NewProjectRuntimeInfo("blood", nil)
	yaml, err := encoding.YAML.Marshal(project)
	if err != nil {
		return err
	}
	if err := write(filepath.Join(dir, "Pulumi.yaml"), yaml); err != nil {
		return err
	}

	deps := []string{"pulumi"}
	sdks := map[string]string{}
	if p, ok := local["pulumi"]; ok {
		sdks["pulumi"] = p
	}
	packages, err := program.CollectNestedPackageSnapshots()
	if err != nil {
		return err
	}
	for _, pkg := range packages {
		if pkg.Name == "pulumi" {
			continue
		}
		name := PackageName(pkg.Name)
		deps = append(deps, name)
		if p, ok := local[pkg.Name]; ok {
			sdks[name] = p
			// SDKs can use other SDKs, which have to be in the workspace too.
			for _, d := range pkg.Dependencies {
				if q, ok := local[d.Name]; ok {
					sdks[PackageName(d.Name)] = q
				}
			}
		}
	}
	sort.Strings(deps[1:])
	for name, p := range sdks {
		if rel, err := filepath.Rel(at, p); err == nil && !strings.HasPrefix(rel, "..") {
			sdks[name] = filepath.ToSlash(rel)
		}
	}
	list, err := json.MarshalIndent(sdks, "", "  ")
	if err != nil {
		return err
	}

	files["package.blood"] = []byte(appManifest(deps))
	files["workspace.blood"] = []byte(workspaceFile)
	files[SDKsFile] = append(list, '\n')
	// `pulumi install` copies these two kinds of SDK in. Those that `pulumi package add` generates are for committing.
	files[".gitignore"] = []byte("/.blood/\n/bin/\n/sdks/pulumi/\n/sdks/pulumi_*/\n")
	for name, data := range files {
		if err := write(filepath.Join(at, name), data); err != nil {
			return err
		}
	}
	return nil
}

func write(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}
