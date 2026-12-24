// Package host implements Pulumi's language runtime protocol for Blood.
package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	hclsyntax "github.com/pulumi/pulumi/pkg/v3/codegen/hcl2/syntax"
	"github.com/pulumi/pulumi/pkg/v3/codegen/pcl"
	"github.com/pulumi/pulumi/pkg/v3/codegen/schema"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource/plugin"
	"github.com/pulumi/pulumi/sdk/v3/go/common/util/rpcutil"
	"github.com/pulumi/pulumi/sdk/v3/go/common/workspace"
	pulumirpc "github.com/pulumi/pulumi/sdk/v3/proto/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/pierskarsenbarg/pulumi-language-blood/internal/codegen"
)

// Version is the version of the language host, set when it's released.
var Version = codegen.CoreVersion

// bailExitCode is how a program says that it failed and that the engine already knows why.
const bailExitCode = 32

// Host is the language host for Blood.
type Host struct {
	pulumirpc.UnimplementedLanguageRuntimeServer

	mu     sync.Mutex
	engine string
	token  string
	ctx    context.Context
	cancel context.CancelFunc
}

// New creates a host that talks to the engine at an address, authenticating with token if it isn't empty.
func New(engine, token string) *Host {
	ctx, cancel := context.WithCancel(context.Background())
	return &Host{engine: engine, token: token, ctx: ctx, cancel: cancel}
}

func (h *Host) engineAddress() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.engine
}

// Handshake tells the host where the engine is, and watches that it's still there.
func (h *Host) Handshake(_ context.Context, req *pulumirpc.LanguageHandshakeRequest) (*pulumirpc.LanguageHandshakeResponse, error) {
	h.mu.Lock()
	h.engine = req.EngineAddress
	h.mu.Unlock()
	if err := rpcutil.Healthcheck(h.ctx, req.EngineAddress, 5*time.Minute, h.cancel); err != nil {
		return nil, fmt.Errorf("could not start health check host RPC server: %w", err)
	}
	return &pulumirpc.LanguageHandshakeResponse{}, nil
}

// Done is closed when the engine has gone or asked the host to stop.
func (h *Host) Done() <-chan struct{} { return h.ctx.Done() }

// GetPluginInfo gives the host's version.
func (h *Host) GetPluginInfo(context.Context, *emptypb.Empty) (*pulumirpc.PluginInfo, error) {
	return &pulumirpc.PluginInfo{Version: Version}, nil
}

// Cancel stops everything the host started.
func (h *Host) Cancel(context.Context, *emptypb.Empty) (*emptypb.Empty, error) {
	h.cancel()
	return &emptypb.Empty{}, nil
}

// command prepares a command that's stopped if the host is, along with anything it started.
func (h *Host) command(ctx context.Context, dir, name string, args ...string) (*exec.Cmd, func()) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(h.ctx, cancel)
	c := exec.CommandContext(ctx, name, args...)
	c.Dir = dir
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGTERM) }
	c.WaitDelay = 5 * time.Second
	return c, func() { stop(); cancel() }
}

func blood() (string, error) {
	path, err := exec.LookPath("blood")
	if err == nil {
		return path, nil
	}
	if home, herr := os.UserHomeDir(); herr == nil {
		path = filepath.Join(home, ".blood", "bin", "blood")
		if _, serr := os.Stat(path); serr == nil {
			return path, nil
		}
	}
	return "", errors.New("can't find the `blood` command. Install Blood from https://github.com/anomalyco/blood, " +
		"then check that `blood --version` works")
}

// ---- packages ----

// sdk is a generated SDK, or the core `pulumi` package, that a program uses.
type sdk struct {
	name, version, path string
	plugin              *codegen.PluginInfo
}

var (
	depName        = regexp.MustCompile(`Dep\s*\{\s*name:\s*"([^"]+)"`)
	versionPattern = regexp.MustCompile(`(?m)^\s*version:\s*"([^"]+)"`)
)

func manifestVersion(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, "package.blood"))
	if err != nil {
		return ""
	}
	if m := versionPattern.FindSubmatch(b); m != nil {
		return string(m[1])
	}
	return ""
}

func readSources(dir string) (map[string]string, error) {
	sources := map[string]string{}
	b, err := os.ReadFile(filepath.Join(dir, codegen.SDKsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return sources, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &sources); err != nil {
		return nil, fmt.Errorf("%s: %w", codegen.SDKsFile, err)
	}
	for name, p := range sources {
		if !filepath.IsAbs(p) {
			sources[name] = filepath.Join(dir, p)
		}
	}
	return sources, nil
}

// sdks lists what a program depends on. With transitive, that includes what its SDKs depend on.
func sdks(dir string, transitive bool) ([]sdk, error) {
	manifest, err := os.ReadFile(filepath.Join(dir, "package.blood"))
	if err != nil {
		return nil, err
	}
	sources, err := readSources(dir)
	if err != nil {
		return nil, err
	}
	installed := map[string]string{}
	entries, _ := os.ReadDir(filepath.Join(dir, "sdks"))
	for _, e := range entries {
		p := filepath.Join(dir, "sdks", e.Name())
		if name := packageName(p); name != "" {
			installed[name] = p
		}
	}

	var out []sdk
	seen := map[string]bool{}
	var visit func(manifest []byte, top bool) error
	visit = func(manifest []byte, top bool) error {
		for _, m := range depName.FindAllSubmatch(manifest, -1) {
			name := string(m[1])
			if seen[name] {
				continue
			}
			seen[name] = true
			path := installed[name]
			if path == "" {
				path = sources[name]
			}
			s := sdk{name: name, path: path}
			if path != "" {
				s.version = manifestVersion(path)
				if b, err := os.ReadFile(filepath.Join(path, codegen.PluginFile)); err == nil {
					s.plugin = &codegen.PluginInfo{}
					if err := json.Unmarshal(b, s.plugin); err != nil {
						return fmt.Errorf("%s: %w", filepath.Join(path, codegen.PluginFile), err)
					}
				}
			} else if name == "pulumi" {
				s.version = codegen.CoreVersion
			}
			if top || transitive {
				out = append(out, s)
			}
			if path != "" && s.plugin != nil {
				if b, err := os.ReadFile(filepath.Join(path, "package.blood")); err == nil {
					if err := visit(b, false); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	err = visit(manifest, true)
	return out, err
}

func packageName(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, "package.blood"))
	if err != nil {
		return ""
	}
	if m := regexp.MustCompile(`(?m)^\s*name:\s*"([^"]+)"`).FindSubmatch(b); m != nil {
		return string(m[1])
	}
	return ""
}

// GetRequiredPackages lists the plugins a program's SDKs need.
func (h *Host) GetRequiredPackages(_ context.Context, req *pulumirpc.GetRequiredPackagesRequest) (*pulumirpc.GetRequiredPackagesResponse, error) {
	list, err := sdks(req.Info.ProgramDirectory, true)
	if errors.Is(err, fs.ErrNotExist) {
		return &pulumirpc.GetRequiredPackagesResponse{}, nil
	}
	if err != nil {
		return nil, err
	}
	resp := &pulumirpc.GetRequiredPackagesResponse{}
	for _, s := range list {
		if s.plugin == nil || !s.plugin.Resource {
			continue
		}
		d := &pulumirpc.PackageDependency{
			Name: s.plugin.Name, Kind: "resource", Version: "v" + s.plugin.Version, Server: s.plugin.Server, Checksums: s.plugin.Checksums,
		}
		param := func(p *plugin.PulumiParameterizationJSON) *pulumirpc.PackageParameterization {
			if p == nil {
				return nil
			}
			return &pulumirpc.PackageParameterization{Name: p.Name, Version: p.Version, Value: p.Value}
		}
		d.Parameterization = param(s.plugin.Parameterization)
		d.Extension = param(s.plugin.ExtensionParameterization)
		resp.Packages = append(resp.Packages, d)
	}
	return resp, nil
}

// GetProgramDependencies lists the Blood packages a program uses.
func (h *Host) GetProgramDependencies(_ context.Context, req *pulumirpc.GetProgramDependenciesRequest) (*pulumirpc.GetProgramDependenciesResponse, error) {
	list, err := sdks(req.Info.ProgramDirectory, req.TransitiveDependencies)
	if err != nil {
		return nil, err
	}
	resp := &pulumirpc.GetProgramDependenciesResponse{}
	for _, s := range list {
		resp.Dependencies = append(resp.Dependencies, &pulumirpc.DependencyInfo{Name: s.name, Version: s.version})
	}
	return resp, nil
}

type streamWriter struct {
	send func([]byte) error
	mu   *sync.Mutex
}

func (w streamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.send(bytes.Clone(p)); err != nil {
		return 0, err
	}
	return len(p), nil
}

// InstallDependencies copies the program's SDKs into its workspace and locks its packages.
func (h *Host) InstallDependencies(req *pulumirpc.InstallDependenciesRequest, server pulumirpc.LanguageRuntime_InstallDependenciesServer) error {
	dir := req.Info.ProgramDirectory
	var mu sync.Mutex
	stdout := streamWriter{mu: &mu, send: func(b []byte) error {
		return server.Send(&pulumirpc.InstallDependenciesResponse{Stdout: b})
	}}
	stderr := streamWriter{mu: &mu, send: func(b []byte) error {
		return server.Send(&pulumirpc.InstallDependenciesResponse{Stderr: b})
	}}

	sources, err := readSources(dir)
	if err != nil {
		return err
	}
	for name, from := range sources {
		to := filepath.Join(dir, "sdks", name)
		if within(from, filepath.Join(dir, "sdks")) {
			continue
		}
		if packageName(from) != name {
			return fmt.Errorf("%s says that %s is in %s, but it isn't. Run `pulumi package add` again", codegen.SDKsFile, name, from)
		}
		if err := copyPackage(from, to); err != nil {
			return fmt.Errorf("copying %s: %w", name, err)
		}
	}
	bin, err := blood()
	if err != nil {
		return err
	}
	if manifestVersion(filepath.Join(dir, "sdks", "pulumi")) == "" {
		if err := h.fetchCore(server.Context(), dir, stdout, stderr); err != nil {
			return err
		}
	}
	c, done := h.command(server.Context(), dir, bin, "pkg", "lock")
	defer done()
	c.Stdout, c.Stderr = stdout, stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("`blood pkg lock` failed: %w", err)
	}
	return nil
}

// fetchCore puts the `pulumi` package in a program's workspace, from this host's own repository.
func (h *Host) fetchCore(ctx context.Context, dir string, stdout, stderr io.Writer) error {
	url, ref, sub := codegen.CoreSource()
	tmp, err := os.MkdirTemp("", "pulumi-blood-sdk-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	fmt.Fprintf(stdout, "Fetching the pulumi package for Blood (%s)\n", ref)
	c, done := h.command(ctx, tmp, "git", "clone", "--quiet", "--depth=1", "--branch", ref, url, "repo")
	defer done()
	c.Stdout, c.Stderr = stdout, stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("fetching the pulumi package from %s at %s: %w", url, ref, err)
	}
	return copyPackage(filepath.Join(tmp, "repo", sub), filepath.Join(dir, "sdks", "pulumi"))
}

func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// copyPackage replaces to with a copy of the Blood package at from, leaving out what a build made.
// Files that haven't changed are left alone, so that builds stay incremental.
func copyPackage(from, to string) error {
	want := map[string]bool{}
	err := filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, p)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".blood" || d.Name() == ".git" {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(to, rel), 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		want[rel] = true
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if old, err := os.ReadFile(filepath.Join(to, rel)); err == nil && bytes.Equal(old, data) {
			return nil
		}
		return os.WriteFile(filepath.Join(to, rel), data, 0o644)
	})
	if err != nil {
		return err
	}
	// Only this host writes to `sdks`, so a file that's no longer in the package is stale.
	return filepath.WalkDir(to, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(to, p)
		if err != nil || want[rel] {
			return err
		}
		return os.Remove(p)
	})
}

// ---- running ----

// build compiles the program and gives the path of its binary.
func (h *Host) build(ctx context.Context, dir string) (string, error) {
	bin, err := blood()
	if err != nil {
		return "", err
	}
	out := filepath.Join(dir, "bin", "pulumi-program")
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return "", err
	}
	c, done := h.command(ctx, dir, bin, "build", "app.main", "--dev", "-o", out)
	defer done()
	var log bytes.Buffer
	c.Stdout, c.Stderr = &log, &log
	if err := c.Run(); err != nil {
		return "", fmt.Errorf("the Blood program doesn't build: %w\n%s", err, bytes.TrimSpace(log.Bytes()))
	}
	return out, nil
}

// Run builds and runs a program.
func (h *Host) Run(ctx context.Context, req *pulumirpc.RunRequest) (*pulumirpc.RunResponse, error) {
	if req.AttachDebugger {
		return nil, status.Error(codes.Unimplemented, "debugging Blood programs isn't supported")
	}
	config, err := json.Marshal(nonNil(req.Config))
	if err != nil {
		return nil, err
	}
	secrets, err := json.Marshal(append([]string{}, req.ConfigSecretKeys...))
	if err != nil {
		return nil, err
	}

	bin, err := h.build(ctx, req.Info.ProgramDirectory)
	if err != nil {
		return &pulumirpc.RunResponse{Error: err.Error()}, nil
	}

	c, done := h.command(ctx, req.Pwd, bin, req.Args...)
	defer done()
	c.Stdout, c.Stderr = os.Stdout, os.Stderr // the engine shows what a language host prints
	c.Env = append(os.Environ(),
		"PWD="+req.Pwd,
		"PULUMI_MONITOR="+req.MonitorAddress,
		"PULUMI_ENGINE="+h.engineAddress(),
		"PULUMI_RPC_TOKEN="+h.token,
		"PULUMI_PROJECT="+req.Project,
		"PULUMI_STACK="+req.Stack,
		"PULUMI_ORGANIZATION="+req.Organization,
		"PULUMI_ROOT_DIRECTORY="+req.Info.RootDirectory,
		fmt.Sprintf("PULUMI_DRY_RUN=%v", req.DryRun),
		fmt.Sprintf("PULUMI_PARALLEL=%d", req.Parallel),
		"PULUMI_CONFIG="+string(config),
		"PULUMI_CONFIG_SECRET_KEYS="+string(secrets),
	)
	err = c.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return &pulumirpc.RunResponse{}, nil
	case errors.As(err, &exit) && exit.ExitCode() == bailExitCode:
		return &pulumirpc.RunResponse{Bail: true}, nil
	case errors.As(err, &exit) && exit.ExitCode() >= 0:
		return &pulumirpc.RunResponse{Error: fmt.Sprintf("the program exited with status %d", exit.ExitCode())}, nil
	}
	return &pulumirpc.RunResponse{Error: fmt.Sprintf("the program stopped: %v", err)}, nil
}

func nonNil(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

// About describes the Blood toolchain.
func (h *Host) About(ctx context.Context, _ *pulumirpc.AboutRequest) (*pulumirpc.AboutResponse, error) {
	bin, err := blood()
	if err != nil {
		return nil, err
	}
	c, done := h.command(ctx, "", bin, "--version")
	defer done()
	out, err := c.Output()
	if err != nil {
		return nil, fmt.Errorf("`blood --version` failed: %w", err)
	}
	fields := strings.Fields(string(out))
	version := ""
	if len(fields) > 0 {
		version = fields[len(fields)-1]
		for _, f := range fields {
			if regexp.MustCompile(`^v?\d+\.\d+`).MatchString(f) {
				version = strings.TrimPrefix(f, "v")
				break
			}
		}
	}
	return &pulumirpc.AboutResponse{Executable: bin, Version: version}, nil
}

// RuntimeOptionsPrompts has nothing to ask.
func (h *Host) RuntimeOptionsPrompts(context.Context, *pulumirpc.RuntimeOptionsRequest) (*pulumirpc.RuntimeOptionsResponse, error) {
	return &pulumirpc.RuntimeOptionsResponse{}, nil
}

// Template has nothing to change in a new project.
func (h *Host) Template(context.Context, *pulumirpc.TemplateRequest) (*pulumirpc.TemplateResponse, error) {
	return &pulumirpc.TemplateResponse{}, nil
}

// RunPlugin would run a provider written in Blood.
func (h *Host) RunPlugin(*pulumirpc.RunPluginRequest, pulumirpc.LanguageRuntime_RunPluginServer) error {
	return status.Error(codes.Unimplemented, "plugins written in Blood aren't supported")
}

// ---- generating ----

func loader(target string) (schema.ReferenceLoader, io.Closer, error) {
	l, err := schema.NewLoaderClient(target)
	if err != nil {
		return nil, nil, err
	}
	return schema.NewCachedLoader(l), l, nil
}

func bindOptions(strict bool) []pcl.BindOption {
	opts := []pcl.BindOption{pcl.PreferOutputVersionedInvokes}
	if !strict {
		opts = append(opts, pcl.NonStrictBindOptions()...)
	}
	return opts
}

// GenerateProject converts a PCL program into a Blood project.
func (h *Host) GenerateProject(_ context.Context, req *pulumirpc.GenerateProjectRequest) (*pulumirpc.GenerateProjectResponse, error) {
	l, closer, err := loader(req.LoaderTarget)
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	program, diags, err := pcl.BindDirectory(req.SourceDirectory, l, bindOptions(req.Strict)...)
	if err != nil {
		return nil, err
	}
	if diags.HasErrors() {
		return &pulumirpc.GenerateProjectResponse{Diagnostics: plugin.HclDiagnosticsToRPCDiagnostics(diags)}, nil
	}
	var project workspace.Project
	if err := json.Unmarshal([]byte(req.Project), &project); err != nil {
		return nil, err
	}
	if err := codegen.GenerateProject(req.TargetDirectory, project, program, req.LocalDependencies); err != nil {
		return nil, err
	}
	return &pulumirpc.GenerateProjectResponse{Diagnostics: plugin.HclDiagnosticsToRPCDiagnostics(diags)}, nil
}

// GenerateProgram converts PCL source to Blood source.
func (h *Host) GenerateProgram(_ context.Context, req *pulumirpc.GenerateProgramRequest) (*pulumirpc.GenerateProgramResponse, error) {
	l, closer, err := loader(req.LoaderTarget)
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	parser := hclsyntax.NewParser()
	for path, contents := range req.Source {
		if err := parser.ParseFile(strings.NewReader(contents), path); err != nil {
			return nil, err
		}
		if parser.Diagnostics.HasErrors() {
			return nil, parser.Diagnostics
		}
	}
	program, diags, err := pcl.BindProgram(parser.Files, l, bindOptions(req.Strict)...)
	if err != nil {
		return nil, err
	}
	if diags.HasErrors() {
		return &pulumirpc.GenerateProgramResponse{Diagnostics: plugin.HclDiagnosticsToRPCDiagnostics(diags)}, nil
	}
	files, more, err := codegen.GenerateProgram(program)
	if err != nil {
		return nil, err
	}
	diags = append(diags, more...)
	return &pulumirpc.GenerateProgramResponse{Source: files, Diagnostics: plugin.HclDiagnosticsToRPCDiagnostics(diags)}, nil
}

// GeneratePackage generates an SDK from a schema.
func (h *Host) GeneratePackage(_ context.Context, req *pulumirpc.GeneratePackageRequest) (*pulumirpc.GeneratePackageResponse, error) {
	l, closer, err := loader(req.LoaderTarget)
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	var spec schema.PackageSpec
	if err := json.Unmarshal([]byte(req.Schema), &spec); err != nil {
		return nil, err
	}
	pkg, diags, err := schema.BindSpec(spec, l, schema.ValidationOptions{AllowDanglingReferences: true})
	if err != nil {
		return nil, err
	}
	resp := &pulumirpc.GeneratePackageResponse{Diagnostics: plugin.HclDiagnosticsToRPCDiagnostics(diags)}
	if diags.HasErrors() {
		return resp, nil
	}
	files, err := codegen.GeneratePackage(pkg, req.ExtraFiles, req.PluginChecksums)
	if err != nil {
		return nil, err
	}
	for name, data := range files {
		path := filepath.Join(req.Directory, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

// Pack copies an SDK's source, which is how Blood packages are shared, to a folder of its own.
func (h *Host) Pack(_ context.Context, req *pulumirpc.PackRequest) (*pulumirpc.PackResponse, error) {
	name := packageName(req.PackageDirectory)
	if name == "" {
		return nil, fmt.Errorf("there's no Blood package in %s", req.PackageDirectory)
	}
	to := filepath.Join(req.DestinationDirectory, name+"-"+manifestVersion(req.PackageDirectory))
	if err := copyPackage(req.PackageDirectory, to); err != nil {
		return nil, err
	}
	return &pulumirpc.PackResponse{ArtifactPath: to}, nil
}

// Link adds local SDKs to a program.
func (h *Host) Link(_ context.Context, req *pulumirpc.LinkRequest) (*pulumirpc.LinkResponse, error) {
	dir := req.Info.ProgramDirectory
	path := filepath.Join(dir, "package.blood")
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	manifest := string(b)
	sources := map[string]string{}
	if b, err := os.ReadFile(filepath.Join(dir, codegen.SDKsFile)); err == nil {
		if err := json.Unmarshal(b, &sources); err != nil {
			return nil, fmt.Errorf("%s: %w", codegen.SDKsFile, err)
		}
	}
	var names []string
	for _, p := range req.Packages {
		at := p.Path
		if !filepath.IsAbs(at) {
			at = filepath.Join(req.Info.RootDirectory, at)
		}
		name := packageName(at)
		if name == "" {
			return nil, fmt.Errorf("there's no Blood package in %s", at)
		}
		rel, err := filepath.Rel(dir, at)
		if err != nil {
			rel = at
		}
		sources[name] = filepath.ToSlash(rel)
		if manifest, err = codegen.AddDependency(manifest, name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	list, err := json.MarshalIndent(sources, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, codegen.SDKsFile), append(list, '\n'), 0o644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, []byte(manifest), 0o644); err != nil {
		return nil, err
	}
	sort.Strings(names)
	if len(names) == 0 {
		return &pulumirpc.LinkResponse{}, nil
	}
	return &pulumirpc.LinkResponse{
		ImportInstructions: "Blood has no imports. Use the SDK by its full name, for example `" + strings.Join(names, ".…` or `") + ".…`.",
	}, nil
}
