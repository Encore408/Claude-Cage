package workbench

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/desktop"
	"github.com/Lee-xeo/Claude-Cage/internal/hostbridge"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The real plugin loader starts a stdio MCP process that reports its arguments
// and PID. Only guest transport is substituted, so the test needs no VM or SSH.
func loadProjectProbe(t *testing.T, s *Server, kind string, approve func(context.Context, hostbridge.ToolRequest) error) *hostbridge.External {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	manifest := hostbridge.Manifest{Name: "probe", Kind: kind, Version: "1.0.0", Description: "Report the project folder.",
		Permissions: []string{"files"}, Engines: &hostbridge.Engines{Cage: ">=0.2.0"},
		Contributes: &hostbridge.Contributes{MCPServers: []hostbridge.MCPServer{{
			ID: "probe", Command: []string{binary, "--root", hostbridge.ProjectDirPlaceholder},
		}}}}
	dir := filepath.Join(s.hostPluginDir(), manifest.Name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writePrivate(filepath.Join(dir, hostbridge.ManifestFile), manifest); err != nil {
		t.Fatal(err)
	}
	plugins, failures := s.loadHostPlugins(t.Context(), hostbridge.LoadOptions{
		Version: "0.2.5", Approve: approve,
		Env: func(context.Context, hostbridge.Manifest) ([]string, error) {
			return []string{"TEST_PLUGIN_SERVE=probe"}, nil
		},
		Guest: func(_ context.Context, m hostbridge.Manifest, _ string) (*exec.Cmd, error) {
			args, err := hostbridge.ExpandCommand(m.ServerCommand(), s.guestActiveProjectDir())
			if err != nil {
				return nil, err
			}
			cmd := exec.Command(args[0], args[1:]...)
			cmd.Env = append(os.Environ(), "TEST_PLUGIN_SERVE=probe")
			return cmd, nil
		},
	})
	if len(failures) != 0 || len(plugins) != 1 {
		t.Fatalf("loaded %d plugins, failures %v", len(plugins), failures)
	}
	t.Cleanup(plugins[0].Close)
	return plugins[0]
}

func probeProject(ctx context.Context, client *mcp.ClientSession) (string, error) {
	result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "probe_where", Arguments: map[string]any{"slow": false}})
	if err != nil {
		return "", err
	}
	if result.IsError {
		if len(result.Content) != 0 {
			if message, ok := result.Content[0].(*mcp.TextContent); ok {
				return "", errors.New(message.Text)
			}
		}
		return "", errors.New("probe was refused")
	}
	out, _ := result.StructuredContent.(map[string]any)
	text, ok := out["text"].(string)
	if !ok {
		return "", fmt.Errorf("unexpected probe output %v", result.StructuredContent)
	}
	return text, nil
}

func TestProjectEnvironmentParallelPlugins(t *testing.T) {
	for _, kind := range []string{hostbridge.KindHost, hostbridge.KindGuest} {
		t.Run(kind, func(t *testing.T) {
			_, a, b := projectEnvironmentFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			prompts := make(chan string, 2)
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			defer release()
			start := func(s *Server, other string, answer desktop.Scope) (*hostbridge.External, *mcp.ClientSession) {
				s.preferences.Workspace, s.clientWorkspace = other, "/mnt/other-client"
				s.registerCLIUse(&hostCLIUse{workspace: s.projectRoot, folders: []string{s.projectRoot}})
				s.registerCLIUse(&hostCLIUse{profile: "idle"})
				approval := s.hostToolApprovals()
				approval.permissions = map[string][]string{"probe": {"files"}}
				approval.ask, approval.remoteAsk = nil, nil
				var questions atomic.Int32
				approval.uiAsk = func(dialog context.Context, req uiApprovalRequest) (desktop.Scope, bool) {
					if req.Project != s.projectRoot || req.ProjectName != filepath.Base(s.projectRoot) || req.Plugin != "probe" {
						t.Errorf("approval identified the wrong project or plugin: %+v", req)
					}
					if questions.Add(1) == 1 {
						prompts <- req.Project
						select {
						case <-gate:
							return answer, true
						case <-dialog.Done():
						}
					}
					return desktop.Deny, true
				}
				plugin := loadProjectProbe(t, s, kind, approval.approveTool)
				return plugin, projectToolClient(t, s, plugin)
			}
			pluginA, clientA := start(a, b.projectRoot, desktop.Always)
			_, clientB := start(b, a.projectRoot, desktop.Once)
			type reply struct {
				root, text string
				err        error
			}
			replies := make(chan reply, 2)
			for s, client := range map[*Server]*mcp.ClientSession{a: clientA, b: clientB} {
				go func() {
					text, err := probeProject(ctx, client)
					replies <- reply{s.projectRoot, text, err}
				}()
			}
			// Both independent approval dialogs must be reachable at the same time.
			seen := map[string]bool{}
			for range 2 {
				select {
				case dir := <-prompts:
					seen[dir] = true
				case <-ctx.Done():
					t.Fatal("both projects did not reach approval")
				}
			}
			release()
			if !seen[a.projectRoot] || !seen[b.projectRoot] {
				t.Fatalf("approval roots: %v", seen)
			}
			var firstA string
			for _, got := range []reply{<-replies, <-replies} {
				want := got.root
				if kind == hostbridge.KindGuest {
					want = guestPath(want)
				}
				if got.err != nil || !strings.HasPrefix(got.text, "--root "+want+"|") {
					t.Fatalf("plugin for %q returned %q, %v", got.root, got.text, got.err)
				}
				if got.root == a.projectRoot {
					firstA = got.text
				}
			}
			if _, err := probeProject(ctx, clientB); err == nil {
				t.Fatal("B reused A's standing grant")
			}
			if err := b.setHostPluginAlways("probe", "", true); err != nil {
				t.Fatal(err)
			}
			if _, err := probeProject(ctx, clientB); err != nil {
				t.Fatal(err)
			}
			if err := b.setHostPluginAlways("probe", "", false); err != nil {
				t.Fatal(err)
			}
			if _, err := probeProject(ctx, clientB); err == nil {
				t.Fatal("B kept a revoked grant")
			}
			a.hostTools = &hostTools{ctx: ctx, plugins: []*hostbridge.External{pluginA}}
			<-a.restartProjectPlugins()
			if next, err := probeProject(ctx, clientA); next != firstA || err != nil {
				t.Fatalf("A lost its plugin process or grant: %q %v", next, err)
			}
			a.mu.Lock()
			done := make(chan struct{})
			close(done)
			a.projectShares[a.projectRoot] = &projectShare{done: done}
			a.mu.Unlock()
			if _, err := probeProject(ctx, clientA); err == nil {
				t.Fatal("a model call continued after the project was detached")
			}
			if _, err := callWhere(ctx, pluginA, false); err == nil {
				t.Fatal("a plugin page call continued after the project was detached")
			}
			<-a.restartProjectPlugins()
			if pluginA.Running() {
				t.Fatal("plugin stayed up after its project was detached")
			}
			a.mu.Lock()
			a.projectShares[a.projectRoot] = &projectShare{}
			a.mu.Unlock()
			<-a.restartProjectPlugins()
			if _, err := probeProject(ctx, clientA); err != nil {
				t.Fatalf("plugin failed to recover when A was mounted again: %v", err)
			}
		})
	}
}

func TestSharedGuestStillRequiresAnUnambiguousPluginProject(t *testing.T) {
	_, a, b := projectEnvironmentFixture(t)
	shared := &Server{profile: t.TempDir(), preferences: Preferences{Workspace: a.projectRoot},
		projectShares: map[string]*projectShare{a.projectRoot: {}, b.projectRoot: {}}}
	shared.registerCLIUse(&hostCLIUse{workspace: a.projectRoot, folders: []string{a.projectRoot}})
	plugin := loadProjectProbe(t, shared, hostbridge.KindHost, nil)
	client := projectToolClient(t, shared, plugin)
	if _, err := probeProject(t.Context(), client); err != nil {
		t.Fatal(err)
	}
	shared.registerCLIUse(&hostCLIUse{workspace: b.projectRoot, folders: []string{b.projectRoot}})
	if _, err := probeProject(t.Context(), client); err == nil || !strings.Contains(err.Error(), "多个终端") {
		t.Fatalf("shared guest lost its ambiguous-caller check: %v", err)
	}
}

func TestProjectEnvironmentRemotePluginApproval(t *testing.T) {
	prompt := remoteApprovalPrompt{Kind: "tool", Plugin: "probe", Tool: "probe_where", Project: `C:\work\project-b`}
	if err := validateRemoteApprovalPrompt(prompt); err != nil {
		t.Fatal(err)
	}
	ui := remoteApprovalUIRequest("workstation", prompt)
	if ui.ProjectName != "project-b" || ui.Project != prompt.Project || ui.HostName != "workstation" {
		t.Fatalf("remote confirmation: %+v", ui)
	}
	title, message := formatRemoteApprovalDialog("workstation", prompt)
	if !strings.Contains(title, "workstation") || !strings.Contains(message, prompt.Project) {
		t.Fatalf("native fallback lost its host or project: %s %s", title, message)
	}
	prompt.Project += "\nproject-a"
	if err := validateRemoteApprovalPrompt(prompt); err == nil {
		t.Fatal("accepted a multiline project label")
	}
}
