package workbench

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/desktop"
	"github.com/Lee-xeo/Claude-Cage/internal/hostbridge"
	"github.com/Lee-xeo/Claude-Cage/internal/vmname"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func projectEnvironmentFixture(t *testing.T) (base string, a, b *Server) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	base = filepath.Join(home, ".claude-cage", "config.json")
	server := func(name string) *Server {
		dir := filepath.Join(home, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		config, root, err := ProjectEnvironmentConfig(base, dir)
		if err != nil {
			t.Fatal(err)
		}
		profile := filepath.Dir(config)
		bound, err := readProjectBinding(profile)
		if err != nil || bound != root {
			t.Fatalf("load binding: %q %v", bound, err)
		}
		return &Server{profile: profile, configPath: config, projectRoot: bound,
			projectShares: map[string]*projectShare{bound: {}}}
	}
	return base, server("project-a"), server("project-b")
}

func TestProjectEnvironmentBinding(t *testing.T) {
	base, a, b := projectEnvironmentFixture(t)
	for _, s := range []*Server{a, b} {
		if err := s.prepareEnvironment(); err != nil {
			t.Fatalf("prepare isolated environment: %v", err)
		}
		if s.workspace() != s.projectRoot {
			t.Fatalf("workload opened %q, want %q", s.workspace(), s.projectRoot)
		}
	}
	tokenA, err := a.hostToolsToken()
	if err != nil {
		t.Fatal(err)
	}
	if tokenB, err := b.hostToolsToken(); err != nil || tokenB == tokenA {
		t.Fatal("environments must have independent MCP credentials")
	}
	// Lima also needs a fixed-name build instance before the first VM exists.
	profile := cage.ProjectEnvironmentProfile(filepath.FromSlash("/Users/developer/.claude-cage"), a.projectRoot)
	if err := cage.ValidateLimaSocketPath(filepath.Join(profile, "state", "lima", vmname.Building)); err != nil {
		t.Fatal(err)
	}
	if cage.StoragePathsOverlap(a.environmentDir(), environmentWorkspace(filepath.Dir(base))) ||
		cage.StoragePathsOverlap(a.environmentDir(), b.environmentDir()) {
		t.Fatal("a guest's transfer mount exposes another environment's downloads")
	}
	if a.profile == b.profile || a.environmentDir() == b.environmentDir() || a.sshTarget() == b.sshTarget() {
		t.Fatal("projects share a profile, transfer directory or guest target")
	}
	config, _, err := ProjectEnvironmentConfig(a.configPath, b.projectRoot)
	if err != nil || config != b.configPath {
		t.Fatalf("selecting a sibling from a project profile: %q %v", config, err)
	}
	results := make(chan error, 8)
	for range cap(results) {
		go func() {
			path, _, err := ProjectEnvironmentConfig(base, a.projectRoot)
			if err == nil && path != a.configPath {
				t.Errorf("inconsistent profile path %q", path)
			}
			results <- err
		}()
	}
	for range cap(results) {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if err := a.ensureProjectShare(b.projectRoot); err == nil {
		t.Fatal("a second project could be mounted in the dedicated environment")
	}
	if _, err := validateWorkspace(b.environmentDir(), a.profile); err == nil {
		t.Fatal("B's transfer directory can be shared from A")
	}
	if _, _, err := ProjectEnvironmentConfig(base, filepath.Dir(base)); err == nil {
		t.Fatal("accepted private profile storage as a project")
	}
	if err := os.WriteFile(filepath.Join(a.profile, projectBindingFile), []byte(b.projectRoot), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readProjectBinding(a.profile); err == nil {
		t.Fatal("a changed binding was accepted")
	}
	if err := os.Remove(filepath.Join(a.profile, projectBindingFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := readProjectBinding(a.profile); err == nil {
		t.Fatal("a missing binding downgraded the controller to unrestricted mode")
	}
}

func TestProjectEnvironmentWithRelocatedProfile(t *testing.T) {
	scratch := t.TempDir()
	home := filepath.Join(scratch, "home with spaces")
	base := filepath.Join(scratch, "config")
	project := filepath.Join(scratch, "my project")
	for _, dir := range []string{home, project} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	config, root, err := ProjectEnvironmentConfig(filepath.Join(base, "config.json"), project)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{profile: filepath.Dir(config), projectRoot: root}
	if err := s.prepareEnvironment(); err != nil {
		t.Fatal(err)
	}
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	if !cage.StorageContains(realBase, s.environmentDir()) {
		t.Fatal("the project put its transfer mount back in the home directory after the profile was relocated")
	}
	peerStorage := filepath.Join(base, "another-profile")
	if err := os.Mkdir(peerStorage, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := validateWorkspace(peerStorage, s.profile); err == nil {
		t.Fatal("a sibling of the relocated configuration can be shared as a project")
	}
}

func TestProjectEnvironmentRejectsRedirectedTransfers(t *testing.T) {
	_, a, b := projectEnvironmentFixture(t)
	if err := b.prepareEnvironment(); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b.environmentDir(), a.environmentDir()); err != nil {
		t.Skipf("test needs directory symlinks: %v", err)
	}
	if err := a.prepareEnvironment(); err == nil {
		t.Fatal("A accepted B's transfer directory")
	}
}

func projectToolClient(t *testing.T, s *Server, plugins ...hostbridge.Plugin) *mcp.ClientSession {
	t.Helper()
	token, err := s.hostToolsToken()
	if err != nil {
		t.Fatal(err)
	}
	bridge, err := hostbridge.Start(token, plugins...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bridge.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "terminal", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: "http://" + bridge.Addr(), MaxRetries: -1,
		HTTPClient: &http.Client{Transport: testBearerTransport{token: token}, Timeout: 10 * time.Second},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestProjectEnvironmentCommandApproval(t *testing.T) {
	_, a, b := projectEnvironmentFixture(t)
	a.preferences.Workspace, b.preferences.Workspace = b.projectRoot, a.projectRoot
	subdir := filepath.Join(a.projectRoot, "src")
	if err := os.Mkdir(subdir, 0700); err != nil {
		t.Fatal(err)
	}
	var askedA, askedB atomic.Int32
	// Both terminals remain registered throughout. Each MCP client uses the
	// same bridge and approval setup its workload controller would create.
	newClient := func(s *Server, dir string, asked *atomic.Int32, answer desktop.Scope) *mcp.ClientSession {
		s.registerCLIUse(&hostCLIUse{workspace: s.projectRoot, folders: []string{s.projectRoot}})
		approval := s.hostToolApprovals()
		approval.ask, approval.remoteAsk = nil, nil
		approval.uiAsk = func(_ context.Context, prompt uiApprovalRequest) (desktop.Scope, bool) {
			asked.Add(1)
			if prompt.Project != s.projectRoot || prompt.Dir != dir ||
				prompt.ProjectName != filepath.Base(s.projectRoot) || !prompt.ProjectGrant {
				t.Errorf("approval attributed to the wrong project: %+v", prompt)
			}
			return answer, true
		}
		command := s.hostCommand(approval, nil)
		if slices.Contains(command.Tools(), "write_local_file") {
			t.Fatal("project commands exposed computer-wide file tools")
		}
		return projectToolClient(t, s, command)
	}
	clientA := newClient(a, subdir, &askedA, desktop.Always)
	clientB := newClient(b, b.projectRoot, &askedB, desktop.Deny)
	run := func(client *mcp.ClientSession, directory string, succeeds bool) {
		t.Helper()
		result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "run_command",
			Arguments: map[string]any{"command": "echo project-test", "dir": directory}})
		if err != nil || result.IsError == succeeds {
			t.Fatalf("dir=%q want success=%v, response=%+v err=%v", directory, succeeds, result, err)
		}
	}
	run(clientA, subdir, true)
	run(clientB, "", false)
	run(clientA, b.projectRoot, false)
	if !a.hostGrantStore().allowed(hostGrantProject+a.projectRoot, []string{"commands"}) ||
		a.hostGrantStore().allowed(hostGrantPlugin+hostCommandsPlugin, hostCommandsPermissions) {
		t.Fatal("Always was not stored solely against project A")
	}
	if err := b.setHostPluginAlways(hostCommandsPlugin, "", true); err != nil {
		t.Fatal(err)
	}
	run(clientA, "", true)
	run(clientB, "", true)
	if err := b.setHostPluginAlways(hostCommandsPlugin, "", false); err != nil {
		t.Fatal(err)
	}
	run(clientB, "", false)
	run(clientA, "", true)
	if askedA.Load() != 1 || askedB.Load() != 2 {
		t.Fatalf("after B revoked its grant, A got %d prompts and B got %d", askedA.Load(), askedB.Load())
	}
}
